package plugin

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/containerd/nri/pkg/api"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

const testCtr = "ctr-1"

var (
	testDevicePath = map[string]string{linstorDevicePathKey: "/dev/drbd1000"}
	testSandbox    = &api.PodSandbox{Id: "sandbox-1", Uid: testUID, Name: "pod", Namespace: "ns"}
)

func TestLiveUpdates(t *testing.T) {
	steps := []struct {
		name        string
		annotations map[string]string
		metadata    map[string]string
		want        []string
	}{
		{
			name:     "no limits",
			metadata: testDevicePath,
		},
		{
			name:        "pod annotation added",
			annotations: map[string]string{"qos.linbit.com/riops": "1000"},
			metadata:    testDevicePath,
			want:        []string{"ctr-1: 0:0 rbps=max wbps=max riops=1000 wiops=max"},
		},
		{
			name:        "nothing changed",
			annotations: map[string]string{"qos.linbit.com/riops": "1000"},
			metadata:    testDevicePath,
		},
		{
			name:        "volume attachment limit added",
			annotations: map[string]string{"qos.linbit.com/riops": "1000"},
			metadata:    map[string]string{"qos.linbit.com/device": "/dev/drbd1000", "qos.linbit.com/riops": "3000", "qos.linbit.com/wbps": "100Mi"},
			want:        []string{"ctr-1: 0:0 rbps=max wbps=104857600 riops=1000 wiops=max"},
		},
		{
			name:     "pod annotation removed",
			metadata: map[string]string{"qos.linbit.com/device": "/dev/drbd1000", "qos.linbit.com/riops": "3000", "qos.linbit.com/wbps": "100Mi"},
			want:     []string{"ctr-1: 0:0 rbps=max wbps=104857600 riops=3000 wiops=max"},
		},
		{
			name:     "all limits removed",
			metadata: testDevicePath,
			want:     []string{"ctr-1: 0:0 rbps=max wbps=max riops=max wiops=max"},
		},
		{
			name:     "still no limits",
			metadata: testDevicePath,
		},
	}

	l, rt := newTestLive(t, testDevicePath)
	if _, _, err := l.CreateContainer(context.Background(), testSandbox, &api.Container{Id: testCtr, Name: "ctr"}); err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		setPodAnnotations(t, l, s.annotations)
		setVAMetadata(t, l, s.metadata)
		if got := reconcile(t, l, rt); !reflect.DeepEqual(got, s.want) {
			t.Errorf("%s: got %q, want %q", s.name, got, s.want)
		}
	}
}

func TestLiveCreateContainerUsesCurrentAnnotations(t *testing.T) {
	sandbox := &api.PodSandbox{Uid: testUID, Name: "pod", Namespace: "ns",
		Annotations: map[string]string{"qos.linbit.com/riops": "1000"}}

	cases := []struct {
		name string
		uid  string
		want string
	}{
		{name: "current pod", uid: testUID, want: "0:0 riops=2000"},
		{name: "pod with the same name", uid: "uid-2", want: "0:0 riops=1000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, _ := newTestLive(t, testDevicePath)
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "ns", UID: types.UID(tc.uid),
				Annotations: map[string]string{"qos.linbit.com/riops": "2000"}}}
			if err := l.pods.Add(pod); err != nil {
				t.Fatal(err)
			}

			adj, _, err := l.CreateContainer(context.Background(), sandbox, &api.Container{Id: testCtr, Name: "ctr"})
			if err != nil {
				t.Fatal(err)
			}
			if got := adj.GetLinux().GetResources().GetUnified()["io.max"]; got != tc.want {
				t.Errorf("io.max: got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLiveContainersFromPodStatus(t *testing.T) {
	l, rt := newTestLive(t, map[string]string{"qos.linbit.com/device": "/dev/drbd1000", "qos.linbit.com/riops": "3000"})
	pod := testPod(nil, testCtr)
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
		{Name: "init", ContainerID: "containerd://init-1", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}},
		{Name: "sidecar", ContainerID: "containerd://sidecar-1", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
	}
	pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{
		Name: "crashing", ContainerID: "containerd://crashing-1", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}},
	})
	setPod(t, l, pod)

	// The io.max of containers that ran before the plugin is unknown, so it is written once.
	want := []string{
		"sidecar-1: 0:0 rbps=max wbps=max riops=3000 wiops=max",
		"ctr-1: 0:0 rbps=max wbps=max riops=3000 wiops=max",
	}
	if got := reconcile(t, l, rt); !reflect.DeepEqual(got, want) {
		t.Errorf("first check: got %q, want %q", got, want)
	}
	if got := reconcile(t, l, rt); got != nil {
		t.Errorf("second check: got %q, want none", got)
	}
}

func TestLiveDryRun(t *testing.T) {
	l, rt := newTestLive(t, testDevicePath)
	l.dryRun = true
	if _, _, err := l.CreateContainer(context.Background(), testSandbox, &api.Container{Id: testCtr, Name: "ctr"}); err != nil {
		t.Fatal(err)
	}

	setPodAnnotations(t, l, map[string]string{"qos.linbit.com/riops": "1000"})
	if got := reconcile(t, l, rt); got != nil {
		t.Errorf("got %q, want no updates", got)
	}
	if got := l.applied[testCtr].limits[testPV].riops; got != 1000 {
		t.Errorf("applied riops: got %d, want 1000", got)
	}
}

func TestLiveUpdateFailureIsRetried(t *testing.T) {
	l, rt := newTestLive(t, testDevicePath)
	if _, _, err := l.CreateContainer(context.Background(), testSandbox, &api.Container{Id: testCtr, Name: "ctr"}); err != nil {
		t.Fatal(err)
	}
	setPodAnnotations(t, l, map[string]string{"qos.linbit.com/riops": "1000"})

	rt.err = errors.New("runc update failed")
	if err := l.reconcile(testUID); err == nil {
		t.Fatal("want error")
	}

	rt.err = nil
	want := []string{"ctr-1: 0:0 rbps=max wbps=max riops=1000 wiops=max"}
	if got := reconcile(t, l, rt); !reflect.DeepEqual(got, want) {
		t.Errorf("retry: got %q, want %q", got, want)
	}
}

func TestLivePartialUpdateFailure(t *testing.T) {
	l, rt := newTestLive(t, map[string]string{"qos.linbit.com/device": "/dev/drbd1000", "qos.linbit.com/riops": "3000"})
	setPod(t, l, testPod(nil, testCtr, "ctr-2"))

	rt.fail = map[string]bool{"ctr-2": true}
	if err := l.reconcile(testUID); err == nil {
		t.Fatal("want error")
	}
	if want := []string{"ctr-1: 0:0 rbps=max wbps=max riops=3000 wiops=max"}; !reflect.DeepEqual(rt.updates, want) {
		t.Errorf("first check: got %q, want %q", rt.updates, want)
	}

	rt.updates, rt.fail = nil, nil
	want := []string{"ctr-2: 0:0 rbps=max wbps=max riops=3000 wiops=max"}
	if got := reconcile(t, l, rt); !reflect.DeepEqual(got, want) {
		t.Errorf("retry: got %q, want %q", got, want)
	}
}

func TestLiveMissingVolumeAttachmentKeepsLimits(t *testing.T) {
	l, rt := newTestLive(t, map[string]string{"qos.linbit.com/device": "/dev/drbd1000", "qos.linbit.com/riops": "3000"})
	if _, _, err := l.CreateContainer(context.Background(), testSandbox, &api.Container{Id: testCtr, Name: "ctr"}); err != nil {
		t.Fatal(err)
	}
	setPod(t, l, testPod(nil, testCtr))

	obj, _, _ := l.vaIndexer.GetByKey("csi-" + testPV)
	if err := l.vaIndexer.Delete(obj); err != nil {
		t.Fatal(err)
	}
	if got := reconcile(t, l, rt); got != nil {
		t.Errorf("got %q, want no updates", got)
	}
	if got := l.applied[testCtr].limits[testPV].riops; got != 3000 {
		t.Errorf("applied riops: got %d, want 3000", got)
	}
}

func TestLiveVolumeAttachmentAddedLater(t *testing.T) {
	l, rt := newTestLive(t, map[string]string{"qos.linbit.com/device": "/dev/drbd1000", "qos.linbit.com/riops": "3000"})
	obj, _, _ := l.vaIndexer.GetByKey("csi-" + testPV)
	if err := l.vaIndexer.Delete(obj); err != nil {
		t.Fatal(err)
	}

	adj, _, err := l.CreateContainer(context.Background(), testSandbox, &api.Container{Id: testCtr, Name: "ctr"})
	if err != nil {
		t.Fatal(err)
	}
	if adj != nil {
		t.Fatalf("got adjustment %v, want none without VolumeAttachment", adj)
	}
	setPod(t, l, testPod(nil, testCtr))

	if err := l.vaIndexer.Add(obj); err != nil {
		t.Fatal(err)
	}
	l.vaAdded(obj)
	if n := l.queue.Len(); n != 1 {
		t.Fatalf("queued pods: got %d, want 1", n)
	}
	want := []string{"ctr-1: 0:0 rbps=max wbps=max riops=3000 wiops=max"}
	if got := reconcile(t, l, rt); !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestLiveContainerNotRunning(t *testing.T) {
	l, rt := newTestLive(t, testDevicePath)
	if _, _, err := l.CreateContainer(context.Background(), testSandbox, &api.Container{Id: testCtr, Name: "ctr"}); err != nil {
		t.Fatal(err)
	}
	pod := testPod(map[string]string{"qos.linbit.com/riops": "1000"})
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "ctr", ContainerID: "containerd://" + testCtr,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
	}}
	setPod(t, l, pod)

	if got := reconcile(t, l, rt); got != nil {
		t.Errorf("got %q, want no updates", got)
	}
}

func TestLiveForgetsRemovedContainers(t *testing.T) {
	l, _ := newTestLive(t, map[string]string{"qos.linbit.com/device": "/dev/drbd1000", "qos.linbit.com/riops": "3000"})
	ctr := &api.Container{Id: testCtr, Name: "ctr"}
	if _, _, err := l.CreateContainer(context.Background(), testSandbox, ctr); err != nil {
		t.Fatal(err)
	}
	if len(l.applied) != 1 {
		t.Fatalf("applied: got %d containers, want 1", len(l.applied))
	}
	if err := l.RemoveContainer(context.Background(), testSandbox, ctr); err != nil {
		t.Fatal(err)
	}
	if len(l.applied) != 0 {
		t.Errorf("after RemoveContainer: got %d containers, want 0", len(l.applied))
	}

	// A deleted pod drops what a reconcile racing with RemoveContainer left behind.
	if _, _, err := l.CreateContainer(context.Background(), testSandbox, ctr); err != nil {
		t.Fatal(err)
	}
	if err := l.reconcile(testUID); err != nil {
		t.Fatal(err)
	}
	if len(l.applied) != 0 {
		t.Errorf("after pod deletion: got %d containers, want 0", len(l.applied))
	}
}

func TestIOMaxChanges(t *testing.T) {
	a := ioLimit{pv: "a", major: 147, minor: 1000, riops: 1000}
	b := ioLimit{pv: "b", major: 147, minor: 1001, wbps: 1024}

	cases := []struct {
		name             string
		applied, desired map[string]ioLimit
		want             []string
	}{
		{name: "unknown, no limits", desired: map[string]ioLimit{}},
		{
			name:    "unknown",
			desired: map[string]ioLimit{"a": a},
			want:    []string{"147:1000 rbps=max wbps=max riops=1000 wiops=max"},
		},
		{name: "unchanged", applied: map[string]ioLimit{"a": a}, desired: map[string]ioLimit{"a": a}},
		{
			name:    "one changed, all written",
			applied: map[string]ioLimit{"a": a, "b": b},
			desired: map[string]ioLimit{"a": {pv: "a", major: 147, minor: 1000, riops: 2000}, "b": b},
			want: []string{
				"147:1000 rbps=max wbps=max riops=2000 wiops=max",
				"147:1001 rbps=max wbps=1024 riops=max wiops=max",
			},
		},
		{
			name:    "limits removed",
			applied: map[string]ioLimit{"a": a, "b": b},
			desired: map[string]ioLimit{"b": b},
			want: []string{
				"147:1000 rbps=max wbps=max riops=max wiops=max",
				"147:1001 rbps=max wbps=1024 riops=max wiops=max",
			},
		},
		{
			name:    "device changed",
			applied: map[string]ioLimit{"a": a},
			desired: map[string]ioLimit{"a": {pv: "a", major: 147, minor: 1002, riops: 1000}},
			want: []string{
				"147:1000 rbps=max wbps=max riops=max wiops=max",
				"147:1002 rbps=max wbps=max riops=1000 wiops=max",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ioMaxChanges(tc.applied, tc.desired); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLiveEventHandlers(t *testing.T) {
	va := func(node string, metadata map[string]string) *storagev1.VolumeAttachment {
		return &storagev1.VolumeAttachment{
			Spec:   storagev1.VolumeAttachmentSpec{NodeName: node},
			Status: storagev1.VolumeAttachmentStatus{AttachmentMetadata: metadata},
		}
	}
	limited := map[string]string{"qos.linbit.com/device": "/dev/drbd1000", "qos.linbit.com/riops": "1000"}

	cases := []struct {
		name   string
		event  func(l *liveUpdater)
		queued int
	}{
		{
			name: "pod qos annotation changed",
			event: func(l *liveUpdater) {
				l.podUpdated(testPod(nil, testCtr), testPod(map[string]string{"qos.linbit.com/riops": "1000"}, testCtr))
			},
			queued: 1,
		},
		{
			name: "other pod annotation changed",
			event: func(l *liveUpdater) {
				l.podUpdated(testPod(nil, testCtr), testPod(map[string]string{"example.com/foo": "bar"}, testCtr))
			},
		},
		{
			name:   "container started",
			event:  func(l *liveUpdater) { l.podUpdated(testPod(nil), testPod(nil, testCtr)) },
			queued: 1,
		},
		{
			name:   "container restarted",
			event:  func(l *liveUpdater) { l.podUpdated(testPod(nil, testCtr), testPod(nil, "ctr-2")) },
			queued: 1,
		},
		{
			name:   "pod deleted",
			event:  func(l *liveUpdater) { l.podDeleted(cache.DeletedFinalStateUnknown{Obj: testPod(nil)}) },
			queued: 1,
		},
		{
			name:   "volume attachment limits changed",
			event:  func(l *liveUpdater) { l.vaUpdated(va(testNode, testDevicePath), va(testNode, limited)) },
			queued: 1,
		},
		{
			name:  "volume attachment of other node",
			event: func(l *liveUpdater) { l.vaUpdated(va("node-2", testDevicePath), va("node-2", limited)) },
		},
		{
			name:  "volume attachment unchanged",
			event: func(l *liveUpdater) { l.vaUpdated(va(testNode, limited), va(testNode, limited)) },
		},
		{
			name:   "volume attachment added",
			event:  func(l *liveUpdater) { l.vaAdded(va(testNode, limited)) },
			queued: 1,
		},
		{
			name:  "volume attachment added without status",
			event: func(l *liveUpdater) { l.vaAdded(va(testNode, nil)) },
		},
		{
			name:  "volume attachment added on other node",
			event: func(l *liveUpdater) { l.vaAdded(va("node-2", limited)) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, _ := newTestLive(t, testDevicePath)
			setPod(t, l, testPod(nil, testCtr))
			tc.event(l)
			if n := l.queue.Len(); n != tc.queued {
				t.Errorf("queued pods: got %d, want %d", n, tc.queued)
			}
		})
	}
}

func TestTrimPod(t *testing.T) {
	running := &corev1.ContainerStateRunning{}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "ns", UID: testUID, Labels: map[string]string{"app": "db"},
			Annotations: map[string]string{"qos.linbit.com/riops": "1000", "kubectl.kubernetes.io/last-applied-configuration": "{}"}},
		Spec: corev1.PodSpec{NodeName: testNode, Containers: []corev1.Container{{Name: "ctr", Env: []corev1.EnvVar{{Name: "A", Value: "b"}}}}},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			InitContainerStatuses: []corev1.ContainerStatus{
				{Name: "init", ContainerID: "containerd://init-1", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "ctr", ContainerID: "containerd://ctr-1", Image: "img", Ready: true, State: corev1.ContainerState{Running: running}},
			},
		},
	}
	want := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "ns", UID: testUID,
			Annotations: map[string]string{"qos.linbit.com/riops": "1000"}},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "ctr", ContainerID: "containerd://ctr-1", State: corev1.ContainerState{Running: running}},
			},
		},
	}
	got, err := trimPod(pod)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestLiveUpdatesFromInformers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	podsDir, hostDir := testDirs(t)
	va := testVA(testDevicePath)
	pod := testPod(nil, testCtr)
	pod.Spec.NodeName = testNode
	k8s := fake.NewClientset(va, pod)

	p, err := New(Options{K8s: k8s, NodeName: testNode, PluginName: "test", PluginIdx: "90",
		KubeletPodsDir: podsDir, HostPrefixDir: hostDir, LiveUpdates: true})
	if err != nil {
		t.Fatal(err)
	}
	updates := make(chan string, 10)
	p.live.update = func(u []*api.ContainerUpdate) ([]*api.ContainerUpdate, error) {
		for _, x := range u {
			updates <- x.GetLinux().GetResources().GetUnified()["io.max"]
		}
		return nil, nil
	}

	p.informerFactory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), p.vasSynced) {
		t.Fatal("VA cache not synced")
	}
	p.live.start(ctx)
	if !cache.WaitForCacheSync(ctx.Done(), p.live.podsSynced) {
		t.Fatal("pod cache not synced")
	}
	if _, _, err := p.live.CreateContainer(ctx, testSandbox, &api.Container{Id: testCtr, Name: "ctr"}); err != nil {
		t.Fatal(err)
	}

	expect := func(want string) {
		t.Helper()
		select {
		case got := <-updates:
			if got != want {
				t.Errorf("io.max: got %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no update, want %q", want)
		}
	}

	pod.Annotations = map[string]string{"qos.linbit.com/riops": "1000"}
	if _, err := k8s.CoreV1().Pods("ns").Update(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-updates:
		t.Fatalf("update %q before the runtime connected", got)
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := p.live.Configure(ctx, "", "", ""); err != nil {
		t.Fatal(err)
	}
	expect("0:0 rbps=max wbps=max riops=1000 wiops=max")

	va.Status.AttachmentMetadata = map[string]string{"qos.linbit.com/device": "/dev/drbd1000", "qos.linbit.com/wbps": "100Mi"}
	if _, err := k8s.StorageV1().VolumeAttachments().Update(ctx, va, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	expect("0:0 rbps=max wbps=104857600 riops=1000 wiops=max")
}

func newTestLive(t *testing.T, metadata map[string]string) (*liveUpdater, *fakeRuntime) {
	t.Helper()
	rt := &fakeRuntime{}
	l := &liveUpdater{
		Plugin:    newTestPlugin(t, metadata),
		pods:      cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{podByUID: indexPodByUID}),
		connected: make(chan struct{}),
		queue:     workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
		applied:   map[string]appliedIO{},
		update:    rt.update,
	}
	t.Cleanup(l.queue.ShutDown)
	return l, rt
}

type fakeRuntime struct {
	updates []string
	err     error
	fail    map[string]bool
}

func (f *fakeRuntime) update(updates []*api.ContainerUpdate) ([]*api.ContainerUpdate, error) {
	if f.err != nil {
		return nil, f.err
	}
	var failed []*api.ContainerUpdate
	for _, u := range updates {
		if f.fail[u.GetContainerId()] {
			failed = append(failed, u)
			continue
		}
		f.updates = append(f.updates, u.GetContainerId()+": "+u.GetLinux().GetResources().GetUnified()["io.max"])
	}
	return failed, nil
}

func reconcile(t *testing.T, l *liveUpdater, rt *fakeRuntime) []string {
	t.Helper()
	if err := l.reconcile(testUID); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := rt.updates
	rt.updates = nil
	return got
}

// testPod returns the test pod with the given running containers, all named ctr.
func testPod(annotations map[string]string, running ...string) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "ns", UID: testUID, Annotations: annotations}}
	for _, id := range running {
		pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{
			Name:        "ctr",
			ContainerID: "containerd://" + id,
			State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		})
	}
	return pod
}

func setPod(t *testing.T, l *liveUpdater, pod *corev1.Pod) {
	t.Helper()
	if err := l.pods.Update(pod); err != nil {
		t.Fatal(err)
	}
}

func setPodAnnotations(t *testing.T, l *liveUpdater, annotations map[string]string) {
	t.Helper()
	setPod(t, l, testPod(annotations, testCtr))
}

func setVAMetadata(t *testing.T, l *liveUpdater, metadata map[string]string) {
	t.Helper()
	obj, ok, err := l.vaIndexer.GetByKey("csi-" + testPV)
	if err != nil || !ok {
		t.Fatalf("get VA: %v", err)
	}
	va := obj.(*storagev1.VolumeAttachment).DeepCopy()
	va.Status.AttachmentMetadata = metadata
	if err := l.vaIndexer.Update(va); err != nil {
		t.Fatal(err)
	}
}
