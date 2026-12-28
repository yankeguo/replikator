package replikator_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yankeguo/replikator"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestLoadConfigFromTestdataAndGVRForms(t *testing.T) {
	t.Parallel()

	opts := replikator.ConfigOptions{
		Clusters: map[string]replikator.Cluster{
			replikator.DefaultClusterName: newMemoryCluster(),
		},
	}

	snap, err := replikator.LoadConfig("testdata", opts)
	require.NoError(t, err)
	require.NotEmpty(t, snap.Digest)
	require.Len(t, snap.Tasks, 3)

	// Verify all canonical GVR forms compile cleanly.
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gvrs.yaml"), []byte(`
resource: secrets
source: { namespace: ns, name: a }
target: { namespace: ".+" }
---
resource: v1/pods
source: { namespace: ns, name: b }
target: { namespace: ".+" }
---
resource: apps/deployments
source: { namespace: ns, name: c }
target: { namespace: ".+" }
---
resource: v1beta1/ingresses
source: { namespace: ns, name: d }
target: { namespace: ".+" }
---
resource: networking.k8s.io/v1/ingresses
source: { namespace: ns, name: e }
target: { namespace: ".+" }
`), 0o644))

	gvrSnap, err := replikator.LoadConfig(dir, opts)
	require.NoError(t, err)
	require.Len(t, gvrSnap.Tasks, 5)
	require.Equal(t, schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, gvrSnap.Tasks[0].Resource())
	require.Equal(t, schema.GroupVersionResource{Version: "v1", Resource: "pods"}, gvrSnap.Tasks[1].Resource())
	require.Equal(t, schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, gvrSnap.Tasks[2].Resource())
	require.Equal(t, schema.GroupVersionResource{Version: "v1beta1", Resource: "ingresses"}, gvrSnap.Tasks[3].Resource())
	require.Equal(t, schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}, gvrSnap.Tasks[4].Resource())
}

func TestLoadConfigDefaultNamespaceClustersDeduplicationAndSymlinks(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	dataDir := filepath.Join(dir, "..data")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))

	body := []byte(`---
# ignored empty document
---
resource: secrets
source:
  name: demo
target:
  namespace: "app-.*"
---
resource: secrets
source:
  cluster: default
  namespace: pod-ns
  name: demo
target:
  cluster: cluster-b
  namespace: "app-.*"
---
resource: secrets
source:
  cluster: cluster-a
  namespace: shared
  name: demo
target:
  cluster: cluster-b
  namespace: "app-.*"
  name: renamed
`)
	targetFile := filepath.Join(dataDir, "tasks.yaml")
	require.NoError(t, os.WriteFile(targetFile, body, 0o644))
	require.NoError(t, os.Symlink(targetFile, filepath.Join(dir, "tasks.yaml")))
	// Ignored entries: non-yaml file and symlinked directory ending in .yaml.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("ignored"), 0o644))
	subDir := filepath.Join(dir, "sub")
	require.NoError(t, os.MkdirAll(subDir, 0o755))
	require.NoError(t, os.Symlink(subDir, filepath.Join(dir, "dir.yaml")))

	opts := replikator.ConfigOptions{
		DefaultNamespace: "pod-ns",
		Clusters: map[string]replikator.Cluster{
			replikator.DefaultClusterName: newMemoryCluster(),
			"cluster-a":                   newMemoryCluster(),
			"cluster-b":                   newMemoryCluster(),
		},
	}

	snap, err := replikator.LoadConfig(dir, opts)
	require.NoError(t, err)
	require.Len(t, snap.Tasks, 3)

	require.Equal(t, replikator.ResourceRef{Cluster: "default", Namespace: "pod-ns", Name: "demo"}, snap.Tasks[0].Source())
	require.Equal(t, replikator.TargetRef{Cluster: "default", NamespacePattern: "app-.*", Name: "demo"}, snap.Tasks[0].Target())
	require.Equal(t, "secrets default:pod-ns/demo -> default:app-.*/demo", snap.Tasks[0].String())

	require.Equal(t, replikator.TargetRef{Cluster: "cluster-b", NamespacePattern: "app-.*", Name: "demo"}, snap.Tasks[1].Target())
	require.Equal(t, replikator.ResourceRef{Cluster: "cluster-a", Namespace: "shared", Name: "demo"}, snap.Tasks[2].Source())
	require.Equal(t, replikator.TargetRef{Cluster: "cluster-b", NamespacePattern: "app-.*", Name: "renamed"}, snap.Tasks[2].Target())

	// ReloadConfig returns changed=false when nothing changed, and changed=true when file updates.
	same, changed, err := replikator.ReloadConfig(dir, snap.Digest, opts)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, snap.Digest, same.Digest)

	// Non-yaml edits do not alter the digest.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("still ignored"), 0o644))
	_, changed, err = replikator.ReloadConfig(dir, snap.Digest, opts)
	require.NoError(t, err)
	require.False(t, changed)

	// Updating YAML content triggers changed=true with a new digest.
	require.NoError(t, os.WriteFile(targetFile, []byte(`
resource: secrets
source: { namespace: pod-ns, name: demo2 }
target: { namespace: ".+" }
`), 0o644))
	next, changed, err := replikator.ReloadConfig(dir, snap.Digest, opts)
	require.NoError(t, err)
	require.True(t, changed)
	require.NotEqual(t, snap.Digest, next.Digest)
	require.Len(t, next.Tasks, 1)
}

func TestLoadConfigValidationErrors(t *testing.T) {
	t.Parallel()

	opts := replikator.ConfigOptions{
		DefaultNamespace: "pod-ns",
		Clusters: map[string]replikator.Cluster{
			replikator.DefaultClusterName: newMemoryCluster(),
			"cluster-a":                   newMemoryCluster(),
		},
	}

	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "invalid gvr",
			yaml:    "resource: a/b/c/d\nsource: { namespace: ns, name: x }\ntarget: { namespace: .+ }\n",
			wantErr: "invalid resource",
		},
		{
			name:    "invalid gvr version",
			yaml:    "resource: networking.k8s.io/not-a-version/ingresses\nsource: { namespace: ns, name: x }\ntarget: { namespace: .+ }\n",
			wantErr: "invalid resource",
		},
		{
			name:    "invalid source cluster",
			yaml:    "resource: secrets\nsource: { cluster: bad/name, namespace: ns, name: x }\ntarget: { namespace: .+ }\n",
			wantErr: "source.cluster",
		},
		{
			name:    "invalid target cluster",
			yaml:    "resource: secrets\nsource: { namespace: ns, name: x }\ntarget: { cluster: -bad, namespace: .+ }\n",
			wantErr: "target.cluster",
		},
		{
			name:    "remote source requires explicit namespace",
			yaml:    "resource: secrets\nsource: { cluster: cluster-a, name: x }\ntarget: { namespace: .+ }\n",
			wantErr: "source.namespace",
		},
		{
			name:    "invalid target regex",
			yaml:    "resource: secrets\nsource: { namespace: ns, name: x }\ntarget: { namespace: \"[\" }\n",
			wantErr: "target.namespace",
		},
		{
			name:    "invalid javascript syntax",
			yaml:    "resource: secrets\nsource: { namespace: ns, name: x }\ntarget: { namespace: .+ }\nmodification: { javascript: \"function(\" }\n",
			wantErr: "modification.javascript",
		},
		{
			name:    "unconfigured target cluster",
			yaml:    "resource: secrets\nsource: { namespace: ns, name: x }\ntarget: { cluster: missing, namespace: .+ }\n",
			wantErr: `target.cluster "missing"`,
		},
		{
			name:    "unconfigured source cluster",
			yaml:    "resource: secrets\nsource: { cluster: missing, namespace: ns, name: x }\ntarget: { namespace: .+ }\n",
			wantErr: `source.cluster "missing"`,
		},
		{
			name: "duplicate task",
			yaml: `
resource: secrets
source: { namespace: ns, name: x }
target: { namespace: ".+" }
---
resource: secrets
source: { namespace: ns, name: x }
target: { namespace: ".+" }
`,
			wantErr: "duplicate task",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "bad.yaml"), []byte(tc.yaml), 0o644))
			_, err := replikator.LoadConfig(dir, opts)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
		})
	}
}
