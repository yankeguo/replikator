package replikator_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yankeguo/replikator"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestKubernetesClusterCRUDAndActiveNamespaces(t *testing.T) {
	t.Parallel()

	_, err := replikator.NewKubernetesCluster(nil, nil)
	require.Error(t, err)

	now := metav1.Now()
	client := kubernetesfake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "b-ns"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "a-ns"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "deleting", DeletionTimestamp: &now, Finalizers: []string{"keep"}}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "terminating"}, Status: corev1.NamespaceStatus{Phase: corev1.NamespaceTerminating}},
	)
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), testSecret("a-ns", "src", "YQ=="))

	var appliedPatch clienttesting.PatchAction
	dyn.PrependReactor("patch", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		appliedPatch = action.(clienttesting.PatchAction)
		return true, &unstructured.Unstructured{}, nil
	})

	cluster, err := replikator.NewKubernetesCluster(client, dyn)
	require.NoError(t, err)

	ctx := context.Background()

	// ListActiveNamespaces excludes terminating namespaces and returns sorted names.
	active, err := cluster.ListActiveNamespaces(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"a-ns", "b-ns"}, active)

	// GetResource returns object or ErrResourceNotFound.
	got, err := cluster.GetResource(ctx, secretGVR, "a-ns", "src")
	require.NoError(t, err)
	require.Equal(t, "src", got.GetName())

	_, err = cluster.GetResource(ctx, secretGVR, "a-ns", "missing")
	require.ErrorIs(t, err, replikator.ErrResourceNotFound)

	// ApplyResource uses Server-Side Apply with Replikator's field manager.
	replica := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": "copy", "namespace": "b-ns"},
	}}
	require.NoError(t, cluster.ApplyResource(ctx, secretGVR, "b-ns", "copy", replica))
	require.NotNil(t, appliedPatch)
	require.Equal(t, "b-ns", appliedPatch.GetNamespace())
	require.Equal(t, "copy", appliedPatch.GetName())

	// DeleteResource deletes existing object and treats NotFound as nil.
	require.NoError(t, cluster.DeleteResource(ctx, secretGVR, "a-ns", "src"))
	_, err = cluster.GetResource(ctx, secretGVR, "a-ns", "src")
	require.ErrorIs(t, err, replikator.ErrResourceNotFound)
	require.NoError(t, cluster.DeleteResource(ctx, secretGVR, "a-ns", "src"))
}

func TestKubernetesClusterWatches(t *testing.T) {
	t.Parallel()

	now := metav1.Now()
	client := kubernetesfake.NewSimpleClientset()
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())

	client.PrependReactor("list", "namespaces", func(action clienttesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.NamespaceList{
			ListMeta: metav1.ListMeta{ResourceVersion: "99"},
			Items: []corev1.Namespace{
				{ObjectMeta: metav1.ObjectMeta{Name: "active-ns"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "term-ns", DeletionTimestamp: &now}},
			},
		}, nil
	})

	nsWatcher := watch.NewRaceFreeFake()
	resWatcher := watch.NewRaceFreeFake()
	gotRV := make(chan string, 1)
	gotSelector := make(chan string, 1)

	client.PrependWatchReactor("namespaces", func(action clienttesting.Action) (bool, watch.Interface, error) {
		gotRV <- action.(clienttesting.WatchAction).GetWatchRestrictions().ResourceVersion
		return true, nsWatcher, nil
	})
	dyn.PrependWatchReactor("secrets", func(action clienttesting.Action) (bool, watch.Interface, error) {
		gotSelector <- action.(clienttesting.WatchAction).GetWatchRestrictions().Fields.String()
		return true, resWatcher, nil
	})

	cluster, err := replikator.NewKubernetesCluster(client, dyn)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// WatchNamespaces returns active snapshot and seeds watch ResourceVersion.
	initial, nsEvents, err := cluster.WatchNamespaces(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"active-ns"}, initial)
	require.Equal(t, "99", <-gotRV)

	// Terminating namespaces and bookmarks are filtered by the adapter.
	nsWatcher.Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "skip-del", DeletionTimestamp: &now}})
	nsWatcher.Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "skip-phase"}, Status: corev1.NamespaceStatus{Phase: corev1.NamespaceTerminating}})
	nsWatcher.Action(watch.Bookmark, &corev1.Namespace{})
	nsWatcher.Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "new-ns"}})

	select {
	case ev := <-nsEvents:
		require.Equal(t, replikator.NamespaceAdded, ev.Type)
		require.Equal(t, "new-ns", ev.Name)
	case <-time.After(2 * time.Second):
		t.Fatal("missing NamespaceAdded event")
	}

	nsWatcher.Delete(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "new-ns"}})
	select {
	case ev := <-nsEvents:
		require.Equal(t, replikator.NamespaceDeleted, ev.Type)
		require.Equal(t, "new-ns", ev.Name)
	case <-time.After(2 * time.Second):
		t.Fatal("missing NamespaceDeleted event")
	}

	// WatchResource passes field selector and translates lifecycle + error events.
	resEvents, err := cluster.WatchResource(ctx, secretGVR, "active-ns", "src")
	require.NoError(t, err)
	require.Contains(t, <-gotSelector, "metadata.name=src")

	obj := &unstructured.Unstructured{}
	obj.SetName("src")
	resWatcher.Action(watch.Bookmark, obj)
	resWatcher.Modify(obj)
	select {
	case ev := <-resEvents:
		require.Equal(t, replikator.ResourceModified, ev.Type)
		require.Equal(t, "src", ev.Name)
	case <-time.After(2 * time.Second):
		t.Fatal("missing ResourceModified event")
	}

	resWatcher.Error(&metav1.Status{Reason: "Expired", Message: "too old"})
	select {
	case ev := <-resEvents:
		require.Equal(t, replikator.ResourceError, ev.Type)
		require.Error(t, ev.Err)
		require.Contains(t, ev.Err.Error(), "too old")
	case <-time.After(2 * time.Second):
		t.Fatal("missing ResourceError event")
	}
}
