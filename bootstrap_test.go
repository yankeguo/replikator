package replikator_test

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yankeguo/replikator"
)

func writeTestKubeconfig(t *testing.T, dir, filename, server string) string {
	t.Helper()
	path := filepath.Join(dir, filename)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	body := []byte(`apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: ` + server + `
users:
- name: u
  user:
    token: t
contexts:
- name: x
  context:
    cluster: c
    user: u
current-context: x
`)
	require.NoError(t, os.WriteFile(path, body, 0o644))
	return path
}

func testBootstrapEnv(home string, vars map[string]string) replikator.BootstrapEnv {
	return replikator.BootstrapEnv{
		Getenv: func(k string) string {
			return vars[k]
		},
		UserHomeDir: func() (string, error) {
			return home, nil
		},
		Stderr: io.Discard,
	}
}

func TestBootstrapResolvesClustersAndFallbacks(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	kubeA := writeTestKubeconfig(t, dir, "kube-a", "https://127.0.0.1:1")
	kubeB := writeTestKubeconfig(t, dir, "kube-b", "https://127.0.0.1:2")
	kubeC := writeTestKubeconfig(t, dir, "kube-c", "https://127.0.0.1:3")
	kubeEq := writeTestKubeconfig(t, dir, "dir=1/kubeconfig", "https://127.0.0.1:4")

	// Single --kubeconfig configures default and expands $MY_CONF.
	cfg, err := replikator.Bootstrap(
		[]string{"-conf", "$MY_CONF", "-kubeconfig", kubeA},
		testBootstrapEnv(t.TempDir(), map[string]string{
			"MY_CONF":                 "/data/conf",
			"KUBERNETES_SERVICE_HOST": "10.0.0.1",
			"KUBECONFIG":              "/should/not/use",
		}),
	)
	require.NoError(t, err)
	require.Equal(t, "/data/conf", cfg.ConfDir)
	require.Empty(t, cfg.DefaultNamespace)
	require.Len(t, cfg.Clusters, 1)
	require.Contains(t, cfg.Clusters, replikator.DefaultClusterName)

	// Path containing '=' in --kubeconfig is always treated as default path.
	cfg, err = replikator.Bootstrap([]string{"-kubeconfig", kubeEq}, testBootstrapEnv(t.TempDir(), nil))
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 1)
	require.Contains(t, cfg.Clusters, replikator.DefaultClusterName)

	// Repeatable --kubeconfigs plus comma-separated entries alongside --kubeconfig.
	cfg, err = replikator.Bootstrap(
		[]string{
			"-kubeconfig", kubeA,
			"-kubeconfigs", "cluster-b=$KUBE_DIR/kube-b",
			"-kubeconfigs", "cluster-c=" + kubeC,
		},
		testBootstrapEnv(t.TempDir(), map[string]string{"KUBE_DIR": dir}),
	)
	require.NoError(t, err)
	require.Equal(t, ".", cfg.ConfDir)
	require.Len(t, cfg.Clusters, 3)
	require.Contains(t, cfg.Clusters, replikator.DefaultClusterName)
	require.Contains(t, cfg.Clusters, "cluster-b")
	require.Contains(t, cfg.Clusters, "cluster-c")

	// Comma-separated KUBECONFIGS env var works alongside KUBECONFIG env var.
	cfg, err = replikator.Bootstrap(
		nil,
		testBootstrapEnv(t.TempDir(), map[string]string{
			"KUBECONFIG":  kubeA,
			"KUBECONFIGS": "cluster-b=" + kubeB + ", cluster-c=" + kubeC + ",",
		}),
	)
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 3)
	require.Contains(t, cfg.Clusters, replikator.DefaultClusterName)
	require.Contains(t, cfg.Clusters, "cluster-b")
	require.Contains(t, cfg.Clusters, "cluster-c")

	// CLI --kubeconfigs overrides the same cluster name from KUBECONFIGS env.
	cfg, err = replikator.Bootstrap(
		[]string{"-kubeconfigs", "cluster-b=" + kubeB},
		testBootstrapEnv(t.TempDir(), map[string]string{
			"KUBECONFIGS": "cluster-b=" + filepath.Join(dir, "missing") + ",cluster-c=" + kubeC,
		}),
	)
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 2)
	require.Contains(t, cfg.Clusters, "cluster-b")
	require.Contains(t, cfg.Clusters, "cluster-c")

	// CLI --kubeconfig overrides default from KUBECONFIGS env.
	cfg, err = replikator.Bootstrap(
		[]string{"-kubeconfig", kubeA},
		testBootstrapEnv(t.TempDir(), map[string]string{
			"KUBECONFIGS": "default=" + filepath.Join(dir, "missing") + ",cluster-b=" + kubeB,
		}),
	)
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 2)
	require.Contains(t, cfg.Clusters, replikator.DefaultClusterName)
	require.Contains(t, cfg.Clusters, "cluster-b")

	// $KUBECONFIG env fallback alone configures default.
	cfg, err = replikator.Bootstrap(nil, testBootstrapEnv(t.TempDir(), map[string]string{"KUBECONFIG": kubeA}))
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 1)
	require.Contains(t, cfg.Clusters, replikator.DefaultClusterName)

	// Without ~/.kube/config, named cluster works without error and omits default.
	emptyHome := t.TempDir()
	cfg, err = replikator.Bootstrap([]string{"-kubeconfigs", "cluster-b=" + kubeB}, testBootstrapEnv(emptyHome, nil))
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 1)
	require.Contains(t, cfg.Clusters, "cluster-b")

	// With valid ~/.kube/config, default is auto-registered alongside named clusters.
	homeWithKube := t.TempDir()
	writeTestKubeconfig(t, homeWithKube, ".kube/config", "https://127.0.0.1:5")
	cfg, err = replikator.Bootstrap([]string{"-kubeconfigs", "cluster-b=" + kubeB}, testBootstrapEnv(homeWithKube, nil))
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 2)
	require.Contains(t, cfg.Clusters, replikator.DefaultClusterName)
	require.Contains(t, cfg.Clusters, "cluster-b")

	// With broken ~/.kube/config (implicit default), explicit named cluster still boots cleanly.
	homeWithBrokenKube := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(homeWithBrokenKube, ".kube"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(homeWithBrokenKube, ".kube", "config"), []byte(":::broken"), 0o644))
	cfg, err = replikator.Bootstrap([]string{"-kubeconfigs", "cluster-b=" + kubeB}, testBootstrapEnv(homeWithBrokenKube, nil))
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 1)
	require.Contains(t, cfg.Clusters, "cluster-b")

	// Implicit broken in-cluster default (e.g. automountServiceAccountToken=false) is skipped when KUBECONFIGS is set.
	cfg, err = replikator.Bootstrap(
		nil,
		testBootstrapEnv(emptyHome, map[string]string{
			"KUBERNETES_SERVICE_HOST": "10.0.0.1",
			"KUBECONFIGS":             "cluster-b=" + kubeB,
		}),
	)
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 1)
	require.Contains(t, cfg.Clusters, "cluster-b")
}

func TestBootstrapRejectsInvalidFlagsAndEnv(t *testing.T) {
	t.Parallel()

	env := testBootstrapEnv(t.TempDir(), nil)

	_, err := replikator.Bootstrap([]string{"-h"}, env)
	require.ErrorIs(t, err, flag.ErrHelp)

	dir := t.TempDir()
	kubeA := writeTestKubeconfig(t, dir, "kube-a", "https://127.0.0.1:1")

	for _, args := range [][]string{
		nil, // missing ~/.kube/config when no flags given
		{"-conf", ""},
		{"-unknown"},
		{"-kubeconfigs", ""},
		{"-kubeconfigs", ","},
		{"-kubeconfigs", kubeA}, // missing name=
		{"-kubeconfigs", "=" + kubeA},
		{"-kubeconfigs", "cluster-b="},
		{"-kubeconfigs", "-bad=" + kubeA},
		{"-kubeconfigs", "bad name=" + kubeA},
		{"-kubeconfigs", "cluster-b=" + kubeA + ",cluster-b=" + kubeA},
		{"-kubeconfigs", "cluster-b=" + kubeA, "-kubeconfigs", "cluster-b=" + kubeA},
		{"-kubeconfig", kubeA, "-kubeconfigs", "default=" + kubeA},
		{"-kubeconfigs", "cluster-b=" + filepath.Join(dir, "missing")},
	} {
		_, err = replikator.Bootstrap(args, env)
		require.Error(t, err, "args: %v", args)
	}

	// Invalid KUBECONFIGS env values are rejected.
	for _, val := range []string{
		kubeA, // missing name=
		"cluster-b=",
		"=/tmp/a",
		"cluster-b=" + kubeA + ",cluster-b=" + kubeA,
	} {
		_, err = replikator.Bootstrap(nil, testBootstrapEnv(t.TempDir(), map[string]string{
			"KUBECONFIGS": val,
		}))
		require.Error(t, err, "KUBECONFIGS=%q", val)
		require.Contains(t, err.Error(), "KUBECONFIGS")
	}

	// Failing in-cluster default is fatal when no explicit clusters were configured.
	_, err = replikator.Bootstrap(nil, testBootstrapEnv(t.TempDir(), map[string]string{
		"KUBERNETES_SERVICE_HOST": "10.0.0.1",
	}))
	require.Error(t, err)
	require.Contains(t, err.Error(), `cluster "default"`)
}
