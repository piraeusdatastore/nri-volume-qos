package plugin

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/containerd/nri/pkg/api"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
)

const (
	qosPrefix      = "qos.linbit.com/"
	podByUID       = "podByUID"
	podSyncTimeout = 10 * time.Second
)

// liveUpdater updates io.max of running containers when their pod annotations
// or VolumeAttachment limits change. It is the NRI handler with --live-updates.
//
// Running containers come from the pod status, not from the NRI Synchronize
// request: that one carries every container of the node with its environment,
// tens of MiB on busy nodes.
type liveUpdater struct {
	*Plugin

	dryRun       bool
	resyncPeriod time.Duration
	podFactory   informers.SharedInformerFactory
	pods         cache.Indexer
	podsSynced   cache.InformerSynced
	// connected is closed when the runtime configures the plugin.
	connected     chan struct{}
	connectedOnce sync.Once
	// queue holds pod UIDs to check.
	queue  workqueue.TypedRateLimitingInterface[string]
	update func([]*api.ContainerUpdate) ([]*api.ContainerUpdate, error)

	mu sync.Mutex
	// applied holds the limits set on containers by container ID, only for
	// containers with limits. Unknown and no limits are the same for ioMaxChanges.
	applied map[string]appliedIO
}

type appliedIO struct {
	podUID string
	limits map[string]ioLimit
}

type runningContainer struct {
	id, name string
}

func newLiveUpdater(p *Plugin, vaInformer cache.SharedIndexInformer, opts Options) (*liveUpdater, error) {
	podFactory := informers.NewSharedInformerFactoryWithOptions(opts.K8s, 0,
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.FieldSelector = fields.OneTermEqualSelector("spec.nodeName", opts.NodeName).String()
		}))
	podInformer := podFactory.Core().V1().Pods().Informer()
	if err := podInformer.SetTransform(trimPod); err != nil {
		return nil, fmt.Errorf("set pod transform: %w", err)
	}
	if err := podInformer.AddIndexers(cache.Indexers{podByUID: indexPodByUID}); err != nil {
		return nil, fmt.Errorf("add pod indexer: %w", err)
	}

	l := &liveUpdater{
		Plugin:       p,
		dryRun:       opts.DryRun,
		resyncPeriod: opts.ResyncPeriod,
		podFactory:   podFactory,
		pods:         podInformer.GetIndexer(),
		podsSynced:   podInformer.HasSynced,
		connected:    make(chan struct{}),
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.NewTypedItemExponentialFailureRateLimiter[string](time.Second, 5*time.Minute),
			workqueue.TypedRateLimitingQueueConfig[string]{}),
		applied: map[string]appliedIO{},
	}
	l.update = func(u []*api.ContainerUpdate) ([]*api.ContainerUpdate, error) {
		return p.stub.UpdateContainers(u)
	}

	if _, err := podInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    l.podAdded,
		UpdateFunc: l.podUpdated,
		DeleteFunc: l.podDeleted,
	}); err != nil {
		return nil, fmt.Errorf("add pod handler: %w", err)
	}
	if _, err := vaInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    l.vaAdded,
		UpdateFunc: l.vaUpdated,
	}); err != nil {
		return nil, fmt.Errorf("add VA handler: %w", err)
	}
	return l, nil
}

// start starts the pod informer and waits up to podSyncTimeout for it, so that
// the pod list and the NRI synchronization do not peak in memory together.
// Then it starts the update worker, which waits for the sync and the runtime.
// Without pod access only live updates stop.
func (l *liveUpdater) start(ctx context.Context) {
	l.podFactory.Start(ctx.Done())
	go func() {
		<-ctx.Done()
		l.queue.ShutDown()
	}()

	klog.InfoS("Waiting for Pod informer cache to sync")
	syncCtx, cancel := context.WithTimeout(ctx, podSyncTimeout)
	defer cancel()
	if !cache.WaitForCacheSync(syncCtx.Done(), l.podsSynced) {
		klog.InfoS("Pod informer cache not synced, live updates start once it is", "timeout", podSyncTimeout)
	}

	go func() {
		if !cache.WaitForCacheSync(ctx.Done(), l.podsSynced) {
			return
		}
		select {
		case <-l.connected:
		case <-ctx.Done():
			return
		}
		klog.InfoS("Live io.max updates enabled", "dryRun", l.dryRun, "resyncPeriod", l.resyncPeriod)
		if l.resyncPeriod > 0 {
			go wait.UntilWithContext(ctx, func(context.Context) { l.enqueueAll() }, l.resyncPeriod)
		}
		l.worker()
	}()
}

// Configure marks the runtime connection as ready for container updates.
func (l *liveUpdater) Configure(_ context.Context, _, _, _ string) (api.EventMask, error) {
	l.connectedOnce.Do(func() { close(l.connected) })
	return 0, nil
}

// CreateContainer sets io.max like Plugin.CreateContainer and records the limits.
func (l *liveUpdater) CreateContainer(_ context.Context, pod *api.PodSandbox, container *api.Container) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	limits, _ := l.resolveIOLimits(pod, container.GetName(), l.podAnnotations(pod))
	l.setApplied(container.GetId(), pod.GetUid(), byPV(limits))
	return ioMaxAdjustment(pod, container, limits), nil, nil
}

// RemoveContainer forgets the limits of the container.
func (l *liveUpdater) RemoveContainer(_ context.Context, _ *api.PodSandbox, container *api.Container) error {
	l.mu.Lock()
	delete(l.applied, container.GetId())
	l.mu.Unlock()
	return nil
}

func (l *liveUpdater) setApplied(id, podUID string, limits map[string]ioLimit) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(limits) == 0 {
		delete(l.applied, id)
		return
	}
	l.applied[id] = appliedIO{podUID: podUID, limits: limits}
}

// forgetPod forgets the limits of the containers of a deleted pod, in case a
// reconcile raced with RemoveContainer.
func (l *liveUpdater) forgetPod(uid string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	maps.DeleteFunc(l.applied, func(_ string, a appliedIO) bool { return a.podUID == uid })
}

func (l *liveUpdater) appliedLimits(id string) map[string]ioLimit {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.applied[id].limits
}

func (l *liveUpdater) enqueueAll() {
	for _, uid := range l.pods.ListIndexFuncValues(podByUID) {
		l.queue.Add(uid)
	}
}

func (l *liveUpdater) worker() {
	for {
		uid, shutdown := l.queue.Get()
		if shutdown {
			return
		}
		if err := l.reconcile(uid); err != nil {
			klog.ErrorS(err, "Failed to update io.max, will retry", "podUID", uid)
			l.queue.AddRateLimited(uid)
		} else {
			l.queue.Forget(uid)
		}
		l.queue.Done(uid)
	}
}

// reconcile writes io.max of the pod's running containers whose limits changed.
// The runtime is called without the lock: it may be waiting for CreateContainer.
func (l *liveUpdater) reconcile(uid string) error {
	pod := l.podByUID(uid)
	if pod == nil {
		l.forgetPod(uid)
		return nil
	}
	sandbox := &api.PodSandbox{Uid: uid, Namespace: pod.Namespace, Name: pod.Name}

	var updates []*api.ContainerUpdate
	next := map[string]map[string]ioLimit{}
	for _, c := range runningContainers(pod) {
		applied := l.appliedLimits(c.id)
		limits, unresolved := l.resolveIOLimits(sandbox, c.name, pod.Annotations)
		desired := byPV(limits)
		// Keep what was applied for volumes not found now, instead of lifting their limits.
		for _, pv := range unresolved {
			if old, ok := applied[pv]; ok {
				desired[pv] = old
			}
		}
		next[c.id] = desired

		lines := ioMaxChanges(applied, desired)
		if len(lines) == 0 {
			continue
		}

		log := klog.Background().WithValues(
			"pod", klog.KRef(pod.Namespace, pod.Name),
			"container", c.name, "ioMax", lines)
		if l.dryRun {
			log.Info("Would update io.max of running container (dry run)")
			continue
		}
		log.Info("Updating io.max of running container")

		u := &api.ContainerUpdate{}
		u.SetContainerId(c.id)
		u.AddLinuxUnified("io.max", strings.Join(lines, "\n"))
		updates = append(updates, u)
	}

	failed := map[string]bool{}
	var err error
	if len(updates) > 0 {
		var failedUpdates []*api.ContainerUpdate
		failedUpdates, err = l.update(updates)
		if err != nil {
			// The runtime may have stopped before some of them.
			failedUpdates = updates
		}
		for _, u := range failedUpdates {
			failed[u.GetContainerId()] = true
		}
	}

	for id, desired := range next {
		if !failed[id] {
			l.setApplied(id, uid, desired)
		}
	}

	if err != nil {
		return fmt.Errorf("update containers: %w", err)
	}
	if len(failed) > 0 {
		return fmt.Errorf("update of %d containers failed", len(failed))
	}
	return nil
}

// ioMaxChanges returns the io.max lines that turn applied into desired, none if
// they are equal: "max" for devices that lose their limits, then all desired
// devices. When applied is unknown (nil), it returns all desired lines.
func ioMaxChanges(applied, desired map[string]ioLimit) []string {
	if applied != nil && maps.Equal(applied, desired) {
		return nil
	}

	devices := map[[2]uint32]bool{}
	var set, lift []string
	for _, l := range desired {
		set = append(set, formatIOMaxEntryFull(l))
		devices[[2]uint32{l.major, l.minor}] = true
	}
	for _, old := range applied {
		dev := [2]uint32{old.major, old.minor}
		if !devices[dev] {
			lift = append(lift, formatIOMaxEntryFull(ioLimit{major: old.major, minor: old.minor}))
			devices[dev] = true
		}
	}
	sort.Strings(set)
	sort.Strings(lift)
	return append(lift, set...)
}

func (l *liveUpdater) podByUID(uid string) *corev1.Pod {
	objs, err := l.pods.ByIndex(podByUID, uid)
	if err != nil || len(objs) == 0 {
		return nil
	}
	pod, _ := objs[0].(*corev1.Pod)
	return pod
}

// podAnnotations returns the current annotations of the pod, or the sandbox
// annotations, which are frozen at pod creation, if the pod is not cached.
func (l *liveUpdater) podAnnotations(pod *api.PodSandbox) map[string]string {
	if p := l.podByUID(pod.GetUid()); p != nil {
		return p.Annotations
	}
	return pod.GetAnnotations()
}

func (l *liveUpdater) podAdded(obj interface{}) {
	if pod, ok := obj.(*corev1.Pod); ok {
		l.queue.Add(string(pod.UID))
	}
}

func (l *liveUpdater) podUpdated(oldObj, newObj interface{}) {
	o, ok1 := oldObj.(*corev1.Pod)
	n, ok2 := newObj.(*corev1.Pod)
	if !ok1 || !ok2 {
		return
	}
	if !maps.Equal(qosEntries(o.Annotations), qosEntries(n.Annotations)) ||
		!slices.Equal(runningContainers(o), runningContainers(n)) {
		l.queue.Add(string(n.UID))
	}
}

func (l *liveUpdater) podDeleted(obj interface{}) {
	if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}
	if pod, ok := obj.(*corev1.Pod); ok {
		l.queue.Add(string(pod.UID))
	}
}

// vaAdded covers a VolumeAttachment that reaches the cache only after the
// container was created without its limits.
func (l *liveUpdater) vaAdded(obj interface{}) {
	va, ok := obj.(*storagev1.VolumeAttachment)
	if !ok || va.Spec.NodeName != l.nodeName {
		return
	}
	md := va.Status.AttachmentMetadata
	if len(qosEntries(md)) > 0 || md[linstorDevicePathKey] != "" {
		l.enqueueAll()
	}
}

func (l *liveUpdater) vaUpdated(oldObj, newObj interface{}) {
	o, ok1 := oldObj.(*storagev1.VolumeAttachment)
	n, ok2 := newObj.(*storagev1.VolumeAttachment)
	if !ok1 || !ok2 || n.Spec.NodeName != l.nodeName {
		return
	}
	om, nm := o.Status.AttachmentMetadata, n.Status.AttachmentMetadata
	if !maps.Equal(qosEntries(om), qosEntries(nm)) || om[linstorDevicePathKey] != nm[linstorDevicePathKey] {
		l.enqueueAll()
	}
}

// runningContainers returns the running containers of the pod, sidecars and
// ephemeral containers included, with the runtime prefix cut off their IDs.
func runningContainers(pod *corev1.Pod) []runningContainer {
	var out []runningContainer
	for _, statuses := range [][]corev1.ContainerStatus{
		pod.Status.InitContainerStatuses,
		pod.Status.ContainerStatuses,
		pod.Status.EphemeralContainerStatuses,
	} {
		for _, s := range statuses {
			if s.State.Running == nil {
				continue
			}
			if _, id, ok := strings.Cut(s.ContainerID, "://"); ok && id != "" {
				out = append(out, runningContainer{id: id, name: s.Name})
			}
		}
	}
	return out
}

func qosEntries(m map[string]string) map[string]string {
	var out map[string]string
	for k, v := range m {
		if strings.HasPrefix(k, qosPrefix) {
			if out == nil {
				out = map[string]string{}
			}
			out[k] = v
		}
	}
	return out
}

func byPV(limits []ioLimit) map[string]ioLimit {
	m := make(map[string]ioLimit, len(limits))
	for _, l := range limits {
		m[l.pv] = l
	}
	return m
}

func indexPodByUID(obj interface{}) ([]string, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil, nil
	}
	return []string{string(pod.UID)}, nil
}

// trimPod keeps only what the plugin reads, to save memory: the pod name,
// namespace, UID, qos annotations and running containers.
func trimPod(obj interface{}) (interface{}, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return obj, nil
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            pod.Name,
			Namespace:       pod.Namespace,
			UID:             pod.UID,
			ResourceVersion: pod.ResourceVersion,
			Annotations:     qosEntries(pod.Annotations),
		},
		Status: corev1.PodStatus{
			InitContainerStatuses:      trimStatuses(pod.Status.InitContainerStatuses),
			ContainerStatuses:          trimStatuses(pod.Status.ContainerStatuses),
			EphemeralContainerStatuses: trimStatuses(pod.Status.EphemeralContainerStatuses),
		},
	}, nil
}

func trimStatuses(statuses []corev1.ContainerStatus) []corev1.ContainerStatus {
	var out []corev1.ContainerStatus
	for _, s := range statuses {
		if s.State.Running != nil {
			out = append(out, corev1.ContainerStatus{
				Name:        s.Name,
				ContainerID: s.ContainerID,
				State:       corev1.ContainerState{Running: s.State.Running},
			})
		}
	}
	return out
}
