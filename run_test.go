package replikator_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yankeguo/replikator"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestRunReplicatesKeepsTasksOnBadReloadAndSwitchesOnValidReload(t *testing.T) {
	t.Parallel()

	defaultCluster := newMemoryCluster("src-ns", "dst-a")
	defaultCluster.SeedResource(secretGVR, testSecret("src-ns", "src-1", "v1"))
	defaultCluster.SeedResource(secretGVR, testSecret("src-ns", "src-2", "v2"))

	clusterB := newMemoryCluster("dst-b")

	dir := t.TempDir()
	path := filepath.Join(dir, "task.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
resource: secrets
source:
  namespace: src-ns
  name: src-1
target:
  namespace: "dst-.*"
  name: copy
`), 0o644))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- replikator.Run(ctx, dir, replikator.RunOptions{
			Clusters: map[string]replikator.Cluster{
				replikator.DefaultClusterName: defaultCluster,
				"cluster-b":                   clusterB,
			},
			PollInterval: 20 * time.Millisecond,
			SessionOptions: replikator.SessionOptions{
				FullSyncInterval:   time.Hour,
				WatchRetryInterval: 15 * time.Millisecond,
				WatchRestartDelay:  10 * time.Millisecond,
			},
		})
	}()

	// Initial task replicates src-1 into default:dst-a/copy.
	defaultCluster.waitUntil(t, 2*time.Second, func() bool {
		obj, ok := defaultCluster.StoredResource(secretGVR, "dst-a", "copy")
		if !ok {
			return false
		}
		tok, _, _ := unstructured.NestedString(obj.Object, "data", "token")
		return tok == "v1"
	})

	// Bad reload (unconfigured cluster) is rejected while the previous task stays active.
	require.NoError(t, os.WriteFile(path, []byte(`
resource: secrets
source:
  namespace: src-ns
  name: src-1
target:
  cluster: unknown-cluster
  namespace: "dst-.*"
`), 0o644))

	defaultCluster.PutResource(secretGVR, testSecret("src-ns", "src-1", "v1-updated"))
	defaultCluster.waitUntil(t, 2*time.Second, func() bool {
		obj, ok := defaultCluster.StoredResource(secretGVR, "dst-a", "copy")
		if !ok {
			return false
		}
		tok, _, _ := unstructured.NestedString(obj.Object, "data", "token")
		return tok == "v1-updated"
	})

	// Valid reload switches to replicating src-2 across clusters into cluster-b:dst-b/copy-2.
	require.NoError(t, os.WriteFile(path, []byte(`
resource: secrets
source:
  cluster: default
  namespace: src-ns
  name: src-2
target:
  cluster: cluster-b
  namespace: "dst-.*"
  name: copy-2
`), 0o644))

	clusterB.waitUntil(t, 2*time.Second, func() bool {
		obj, ok := clusterB.StoredResource(secretGVR, "dst-b", "copy-2")
		if !ok {
			return false
		}
		tok, _, _ := unstructured.NestedString(obj.Object, "data", "token")
		return tok == "v2"
	})

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not stop after cancellation")
	}
}

func TestRunRejectsInvalidStartupConfig(t *testing.T) {
	t.Parallel()

	cluster := newMemoryCluster()
	opts := replikator.RunOptions{
		Clusters: map[string]replikator.Cluster{
			replikator.DefaultClusterName: cluster,
		},
	}

	err := replikator.Run(context.Background(), filepath.Join(t.TempDir(), "missing"), opts)
	require.Error(t, err)

	badDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(badDir, "task.yaml"), []byte("resource: a/b/c/d\n"), 0o644))
	err = replikator.Run(context.Background(), badDir, opts)
	require.Error(t, err)

	unknownClusterDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(unknownClusterDir, "task.yaml"), []byte(`
resource: secrets
source: { namespace: src-ns, name: src }
target: { cluster: cluster-b, namespace: "dst-.*" }
`), 0o644))
	err = replikator.Run(context.Background(), unknownClusterDir, opts)
	require.Error(t, err)
	require.Contains(t, err.Error(), `target.cluster "cluster-b"`)
}
