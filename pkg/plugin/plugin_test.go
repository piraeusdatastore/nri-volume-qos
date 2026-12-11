package plugin

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/nri/pkg/api"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
)

const (
	testNode = "node-1"
	testPV   = "pvc-1"
	testUID  = "uid-1"
)

func TestCreateContainerIOMax(t *testing.T) {
	cases := []struct {
		name     string
		metadata map[string]string
		want     string
	}{
		{
			name: "no limits",
		},
		{
			name:     "volume attachment limits",
			metadata: map[string]string{"qos.linbit.com/device": "/dev/drbd1000", "qos.linbit.com/riops": "3000"},
			want:     "0:0 riops=3000",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, tc.metadata)
			pod := &api.PodSandbox{Uid: testUID, Name: "pod", Namespace: "ns"}

			adj, _, err := p.CreateContainer(context.Background(), pod, &api.Container{Name: "ctr"})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got := adj.GetLinux().GetResources().GetUnified()["io.max"]
			if got != tc.want {
				t.Errorf("io.max: got %q, want %q", got, tc.want)
			}
		})
	}
}

// newTestPlugin returns a plugin with one filesystem CSI volume for testUID, attached
// on testNode with the given metadata. A regular file stands in for the device, so
// its major:minor is 0:0.
func newTestPlugin(t *testing.T, metadata map[string]string) *Plugin {
	t.Helper()
	podsDir, hostDir := testDirs(t)

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{vaByNodeAndPV: indexVAByNodeAndPV})
	if err := indexer.Add(testVA(metadata)); err != nil {
		t.Fatal(err)
	}

	return &Plugin{
		nodeName:       testNode,
		kubeletPodsDir: podsDir,
		hostPrefixDir:  hostDir,
		vaIndexer:      indexer,
	}
}

// testDirs returns a kubelet pods directory with one filesystem CSI volume for
// testUID and a host directory with its device.
func testDirs(t *testing.T) (podsDir, hostDir string) {
	t.Helper()
	root := t.TempDir()
	podsDir = filepath.Join(root, "pods")
	hostDir = filepath.Join(root, "host")

	for _, dir := range []string{
		filepath.Join(podsDir, testUID, "volumes", "kubernetes.io~csi", testPV, "mount"),
		filepath.Join(hostDir, "dev"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(hostDir, "dev", "drbd1000"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return podsDir, hostDir
}

func testVA(metadata map[string]string) *storagev1.VolumeAttachment {
	pv := testPV
	return &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "csi-" + testPV},
		Spec: storagev1.VolumeAttachmentSpec{
			Attacher: "linstor.csi.linbit.com",
			NodeName: testNode,
			Source:   storagev1.VolumeAttachmentSource{PersistentVolumeName: &pv},
		},
		Status: storagev1.VolumeAttachmentStatus{Attached: true, AttachmentMetadata: metadata},
	}
}
