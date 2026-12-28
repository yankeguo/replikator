package replikator_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yankeguo/replikator"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestReplicaProjectionPrepareSanitizeAndIsolate(t *testing.T) {
	t.Parallel()

	proj, err := replikator.NewReplicaProjection(replikator.ReplicaProjectionSpec{
		SourceCluster:   "cluster-a",
		SourceNamespace: "src-ns",
		SourceName:      "src",
		TargetCluster:   "cluster-b",
		TargetName:      "copy",
		JSONPatch: []any{
			map[string]any{"op": "remove", "path": "/status"},
			map[string]any{"op": "replace", "path": "/data/token", "value": "patched"},
		},
		JavaScript: `
			resource.metadata.labels = resource.metadata.labels || {};
			resource.metadata.labels.copied = "yes";
			resource.data.token = resource.data.token.toUpperCase();
		`,
	})
	require.NoError(t, err)

	src := testSecret("src-ns", "src", "orig")
	prepared, err := proj.Prepare(src)
	require.NoError(t, err)

	replicaA := prepared.ForNamespace("dst-a")
	replicaB := prepared.ForNamespace("dst-b")

	// Mutating replicaA must not leak into replicaB.
	replicaA.SetLabels(map[string]string{"mutated": "true"})

	require.Equal(t, "dst-a", replicaA.GetNamespace())
	require.Equal(t, "dst-b", replicaB.GetNamespace())
	require.Equal(t, "copy", replicaB.GetName())
	require.Empty(t, string(replicaB.GetUID()))
	require.Empty(t, replicaB.GetResourceVersion())
	require.Equal(t, map[string]string{"app": "demo", "copied": "yes"}, replicaB.GetLabels())
	require.Equal(t, map[string]string{
		"note":                               "keep",
		replikator.AnnotationManaged:         "true",
		replikator.AnnotationSourceCluster:   "cluster-a",
		replikator.AnnotationSourceNamespace: "src-ns",
		replikator.AnnotationSourceName:      "src",
	}, replicaB.GetAnnotations())

	token, found, err := unstructured.NestedString(replicaB.Object, "data", "token")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "PATCHED", token)

	_, found, err = unstructured.NestedFieldNoCopy(replicaB.Object, "status")
	require.NoError(t, err)
	require.False(t, found)
	_, found, err = unstructured.NestedFieldNoCopy(replicaB.Object, "metadata", "ownerReferences")
	require.NoError(t, err)
	require.False(t, found)
}

func TestReplicaProjectionFingerprintIgnoresVolatileMetadataAndStatus(t *testing.T) {
	t.Parallel()

	proj, err := replikator.NewReplicaProjection(replikator.ReplicaProjectionSpec{
		SourceNamespace: "src-ns",
		SourceName:      "src",
	})
	require.NoError(t, err)

	base := testSecret("src-ns", "src", "YQ==")
	fp1, err := proj.Fingerprint(base)
	require.NoError(t, err)

	volatileOnly := testSecret("src-ns", "src", "YQ==")
	volatileOnly.SetResourceVersion("99")
	volatileOnly.SetUID("uid-999")
	volatileOnly.Object["status"] = map[string]any{"phase": "Changed"}
	fp2, err := proj.Fingerprint(volatileOnly)
	require.NoError(t, err)
	require.Equal(t, fp1, fp2)

	dataChanged := testSecret("src-ns", "src", "Yw==")
	fp3, err := proj.Fingerprint(dataChanged)
	require.NoError(t, err)
	require.NotEqual(t, fp1, fp3)
}

func TestReplicaProjectionValidationTimeoutAndErrors(t *testing.T) {
	t.Parallel()

	// Invalid JavaScript syntax fails at compile time.
	_, err := replikator.NewReplicaProjection(replikator.ReplicaProjectionSpec{
		SourceNamespace: "src-ns",
		SourceName:      "src",
		JavaScript:      "function(",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "modification.javascript")

	// Script timeout returns ErrScriptTimeout.
	timeoutProj, err := replikator.NewReplicaProjection(replikator.ReplicaProjectionSpec{
		SourceNamespace: "src-ns",
		SourceName:      "src",
		JavaScript:      "while(true){}",
		ScriptTimeout:   30 * time.Millisecond,
	})
	require.NoError(t, err)
	_, err = timeoutProj.Prepare(testSecret("src-ns", "src", "YQ=="))
	require.ErrorIs(t, err, replikator.ErrScriptTimeout)

	// Scripts producing non-object JSON are rejected.
	for _, script := range []string{
		`resource = undefined`,
		`resource = null`,
		`resource = "string"`,
		`resource = 123`,
		`resource = [1, 2, 3]`,
	} {
		p, err := replikator.NewReplicaProjection(replikator.ReplicaProjectionSpec{
			SourceNamespace: "src-ns",
			SourceName:      "src",
			JavaScript:      script,
		})
		require.NoError(t, err)
		_, err = p.Prepare(testSecret("src-ns", "src", "YQ=="))
		require.Error(t, err, "script: %s", script)
	}

	// JSONPatch replacing root with null is rejected.
	nullPatch, err := replikator.NewReplicaProjection(replikator.ReplicaProjectionSpec{
		SourceNamespace: "src-ns",
		SourceName:      "src",
		JSONPatch:       []any{map[string]any{"op": "replace", "path": "", "value": nil}},
	})
	require.NoError(t, err)
	_, err = nullPatch.Prepare(testSecret("src-ns", "src", "YQ=="))
	require.Error(t, err)
}

func TestReplicaProjectionOwnershipAndLegacyCompatibility(t *testing.T) {
	t.Parallel()

	defaultProj, err := replikator.NewReplicaProjection(replikator.ReplicaProjectionSpec{
		SourceNamespace: "src-ns",
		SourceName:      "src",
		TargetName:      "copy",
	})
	require.NoError(t, err)

	crossProj, err := replikator.NewReplicaProjection(replikator.ReplicaProjectionSpec{
		SourceCluster:   "cluster-a",
		SourceNamespace: "src-ns",
		SourceName:      "src",
		TargetCluster:   "default",
		TargetName:      "copy",
	})
	require.NoError(t, err)

	// Freshly prepared replica is owned only by its own projection.
	prepared, err := crossProj.Prepare(testSecret("src-ns", "src", "YQ=="))
	require.NoError(t, err)
	crossReplica := prepared.ForNamespace("dst-a")
	require.True(t, crossProj.Owns(crossReplica))
	require.False(t, defaultProj.Owns(crossReplica))

	// Legacy replica (missing AnnotationSourceCluster) matches only default -> default.
	legacy := testSecret("dst-a", "copy", "YQ==")
	legacy.SetAnnotations(map[string]string{
		replikator.AnnotationManaged:         "true",
		replikator.AnnotationSourceNamespace: "src-ns",
		replikator.AnnotationSourceName:      "src",
	})
	require.True(t, defaultProj.Owns(legacy))
	require.False(t, crossProj.Owns(legacy))

	// Unmanaged or nil objects are never owned.
	require.False(t, defaultProj.Owns(nil))
	require.False(t, defaultProj.Owns(testSecret("dst-a", "copy", "YQ==")))
}
