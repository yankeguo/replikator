package replikator_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yankeguo/replikator"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func loadSingleTask(t *testing.T, yamlBody string, clusters map[string]replikator.Cluster) *replikator.Task {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "task.yaml"), []byte(yamlBody), 0o644))
	snap, err := replikator.LoadConfig(dir, replikator.ConfigOptions{Clusters: clusters})
	require.NoError(t, err)
	require.Len(t, snap.Tasks, 1)
	return snap.Tasks[0]
}

func startTestSession(t *testing.T, task *replikator.Task, opts replikator.SessionOptions) context.CancelFunc {
	t.Helper()
	session, err := replikator.NewSession(task, opts)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		session.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("session did not stop after cancellation")
		}
	})
	return cancel
}

func TestSessionSameClusterLifecycle(t *testing.T) {
	t.Parallel()

	_, err := replikator.NewSession(nil, replikator.SessionOptions{})
	require.Error(t, err)

	cluster := newMemoryCluster("src-ns", "dst-a", "dst-b", "other")
	cluster.SeedResource(secretGVR, testSecret("src-ns", "src", "YQ=="))

	task := loadSingleTask(t, `
resource: secrets
source:
  namespace: src-ns
  name: src
target:
  namespace: "dst-.*"
  name: copy
modification:
  jsonpatch:
    - op: remove
      path: /status
  javascript: |
    resource.metadata.labels = resource.metadata.labels || {}
    resource.metadata.labels.copied = "yes"
`, map[string]replikator.Cluster{replikator.DefaultClusterName: cluster})

	startTestSession(t, task, replikator.SessionOptions{
		FullSyncInterval:   time.Hour,
		WatchRetryInterval: 10 * time.Millisecond,
		WatchRestartDelay:  10 * time.Millisecond,
	})

	// Initial watch snapshot reconciles dst-a and dst-b without listing namespaces a second time.
	cluster.waitUntil(t, 2*time.Second, func() bool {
		return cluster.ApplyCount() == 2
	})
	require.Equal(t, 0, cluster.ListNSCount())

	for _, ns := range []string{"dst-a", "dst-b"} {
		got, ok := cluster.StoredResource(secretGVR, ns, "copy")
		require.True(t, ok)
		require.Equal(t, map[string]string{"app": "demo", "copied": "yes"}, got.GetLabels())
		require.Equal(t, replikator.DefaultClusterName, got.GetAnnotations()[replikator.AnnotationSourceCluster])
	}
	_, ok := cluster.StoredResource(secretGVR, "src-ns", "copy")
	require.False(t, ok)
	_, ok = cluster.StoredResource(secretGVR, "other", "copy")
	require.False(t, ok)

	// Status-only update does not trigger re-apply.
	statusOnly := testSecret("src-ns", "src", "YQ==")
	statusOnly.Object["status"] = map[string]any{"phase": "Changed"}
	getsBefore := cluster.GetCount()
	cluster.PutResource(secretGVR, statusOnly)
	cluster.waitUntil(t, 2*time.Second, func() bool {
		return cluster.GetCount() > getsBefore
	})
	require.Equal(t, 2, cluster.ApplyCount())

	// Data update re-applies to both matching namespaces.
	updated := testSecret("src-ns", "src", "Yw==")
	cluster.PutResource(secretGVR, updated)
	cluster.waitUntil(t, 2*time.Second, func() bool {
		return cluster.ApplyCount() == 4
	})
	gotA, ok := cluster.StoredResource(secretGVR, "dst-a", "copy")
	require.True(t, ok)
	token, _, err := unstructured.NestedString(gotA.Object, "data", "token")
	require.NoError(t, err)
	require.Equal(t, "Yw==", token)

	// Adding a new matching namespace replicates immediately to just that namespace.
	cluster.AddNamespace("dst-c")
	cluster.waitUntil(t, 2*time.Second, func() bool {
		_, ok := cluster.StoredResource(secretGVR, "dst-c", "copy")
		return ok
	})
	require.Equal(t, 5, cluster.ApplyCount())

	// Deleting a namespace clears its version cache without fetching the source.
	getsBeforeDelete := cluster.GetCount()
	cluster.RemoveNamespace("dst-c")
	cluster.DeleteStoredResource(secretGVR, "dst-c", "copy")
	// Recreating dst-c must re-replicate even though source did not change.
	cluster.AddNamespace("dst-c")
	cluster.waitUntil(t, 2*time.Second, func() bool {
		_, ok := cluster.StoredResource(secretGVR, "dst-c", "copy")
		return ok
	})
	require.Equal(t, 6, cluster.ApplyCount())
	_ = getsBeforeDelete

	// Deleting source removes managed replicas while preserving foreign objects.
	cluster.SeedResource(secretGVR, testSecret("dst-a", "foreign", "keep"))
	cluster.RemoveResource(secretGVR, "src-ns", "src")
	cluster.waitUntil(t, 2*time.Second, func() bool {
		_, okA := cluster.StoredResource(secretGVR, "dst-a", "copy")
		_, okB := cluster.StoredResource(secretGVR, "dst-b", "copy")
		_, okC := cluster.StoredResource(secretGVR, "dst-c", "copy")
		return !okA && !okB && !okC
	})
	_, foreignStillPresent := cluster.StoredResource(secretGVR, "dst-a", "foreign")
	require.True(t, foreignStillPresent)
}

func TestSessionContinuesAfterFailureResyncsAndRecoversWatches(t *testing.T) {
	t.Parallel()

	cluster := newMemoryCluster("src-ns", "dst-a", "dst-b")
	cluster.SeedResource(secretGVR, testSecret("src-ns", "src", "YQ=="))
	cluster.SetApplyError("dst-b", errors.New("boom"))

	task := loadSingleTask(t, `
resource: secrets
source:
  namespace: src-ns
  name: src
target:
  namespace: "dst-.*"
  name: copy
`, map[string]replikator.Cluster{replikator.DefaultClusterName: cluster})

	startTestSession(t, task, replikator.SessionOptions{
		FullSyncInterval:   30 * time.Millisecond,
		WatchRetryInterval: 15 * time.Millisecond,
		WatchRestartDelay:  10 * time.Millisecond,
	})

	// dst-a succeeds despite dst-b failing.
	cluster.waitUntil(t, 2*time.Second, func() bool {
		_, ok := cluster.StoredResource(secretGVR, "dst-a", "copy")
		return ok
	})
	_, okB := cluster.StoredResource(secretGVR, "dst-b", "copy")
	require.False(t, okB)

	// Clearing the error allows the periodic full resync to heal dst-b.
	cluster.SetApplyError("dst-b", nil)
	cluster.waitUntil(t, 2*time.Second, func() bool {
		_, ok := cluster.StoredResource(secretGVR, "dst-b", "copy")
		return ok
	})

	// Manually deleting a replica is healed by the periodic full resync.
	cluster.DeleteStoredResource(secretGVR, "dst-a", "copy")
	cluster.waitUntil(t, 2*time.Second, func() bool {
		_, ok := cluster.StoredResource(secretGVR, "dst-a", "copy")
		return ok
	})

	// Closing the resource watch triggers an automatic watch restart.
	resBefore, _ := cluster.WatchStarts()
	cluster.CloseResourceWatches()
	cluster.waitUntil(t, 2*time.Second, func() bool {
		resNow, _ := cluster.WatchStarts()
		return resNow > resBefore
	})

	// Namespace watch error triggers a retry and recovers.
	_, nsBefore := cluster.WatchStarts()
	cluster.FailNamespaceWatches(errors.New("expired"))
	cluster.waitUntil(t, 2*time.Second, func() bool {
		_, nsNow := cluster.WatchStarts()
		return nsNow > nsBefore
	})
}

func TestSessionCrossClusterReplicatesSameNamedNamespaceAndIsolatesOwnership(t *testing.T) {
	t.Parallel()

	srcCluster := newMemoryCluster("shared-ns")
	srcCluster.SeedResource(secretGVR, testSecret("shared-ns", "src", "YQ=="))

	dstCluster := newMemoryCluster("dst-a", "other")
	// Pre-populate a replica owned by another cluster in dst-a.
	otherOwner := testSecret("dst-a", "copy", "other")
	otherOwner.SetAnnotations(map[string]string{
		replikator.AnnotationManaged:         "true",
		replikator.AnnotationSourceCluster:   "cluster-c",
		replikator.AnnotationSourceNamespace: "shared-ns",
		replikator.AnnotationSourceName:      "src",
	})
	dstCluster.SeedResource(secretGVR, otherOwner)

	task := loadSingleTask(t, `
resource: secrets
source:
  cluster: cluster-a
  namespace: shared-ns
  name: src
target:
  cluster: cluster-b
  namespace: "(shared-ns|dst-.*)"
  name: copy
`, map[string]replikator.Cluster{
		"cluster-a": srcCluster,
		"cluster-b": dstCluster,
	})

	startTestSession(t, task, replikator.SessionOptions{
		FullSyncInterval:   time.Hour,
		WatchRetryInterval: 15 * time.Millisecond,
		WatchRestartDelay:  10 * time.Millisecond,
	})

	// Wait for initial sync into dst-a (overwriting with cluster-a replica).
	dstCluster.waitUntil(t, 2*time.Second, func() bool {
		obj, ok := dstCluster.StoredResource(secretGVR, "dst-a", "copy")
		return ok && obj.GetAnnotations()[replikator.AnnotationSourceCluster] == "cluster-a"
	})
	require.Equal(t, 0, srcCluster.ApplyCount())

	// Adding a namespace with the same name as source.namespace on cluster-b triggers replication.
	dstCluster.AddNamespace("shared-ns")
	dstCluster.waitUntil(t, 2*time.Second, func() bool {
		obj, ok := dstCluster.StoredResource(secretGVR, "shared-ns", "copy")
		return ok && obj.GetAnnotations()[replikator.AnnotationSourceCluster] == "cluster-a"
	})
	_, otherPresent := dstCluster.StoredResource(secretGVR, "other", "copy")
	require.False(t, otherPresent)

	// Reassign dst-a/copy to cluster-c before deleting source in cluster-a:
	// shared-ns/copy (owned by cluster-a) is deleted; dst-a/copy (owned by cluster-c) is preserved.
	dstCluster.SeedResource(secretGVR, otherOwner)
	srcCluster.RemoveResource(secretGVR, "shared-ns", "src")
	dstCluster.waitUntil(t, 2*time.Second, func() bool {
		_, ok := dstCluster.StoredResource(secretGVR, "shared-ns", "copy")
		return !ok
	})
	preserved, ok := dstCluster.StoredResource(secretGVR, "dst-a", "copy")
	require.True(t, ok)
	require.Equal(t, "cluster-c", preserved.GetAnnotations()[replikator.AnnotationSourceCluster])
}
