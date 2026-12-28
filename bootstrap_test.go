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
	kubeEq := writeTestKubeconfig(t, dir, "dir=1/kubeconfig", "https://127.0.0.1:3")

	// Single unnamed --kubeconfig configures default and expands $MY_CONF.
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

	// Multiple kubeconfigs including explicit default and env-expanded path.
	cfg, err = replikator.Bootstrap(
		[]string{
			"-kubeconfig", "default=" + kubeA,
			"-kubeconfig", "cluster-b=$KUBE_DIR/kube-b",
		},
		testBootstrapEnv(t.TempDir(), map[string]string{"KUBE_DIR": dir}),
	)
	require.NoError(t, err)
	require.Equal(t, ".", cfg.ConfDir)
	require.Len(t, cfg.Clusters, 2)
	require.Contains(t, cfg.Clusters, replikator.DefaultClusterName)
	require.Contains(t, cfg.Clusters, "cluster-b")

	// Path containing '=' is treated as default cluster path, not name=path.
	cfg, err = replikator.Bootstrap([]string{"-kubeconfig", kubeEq}, testBootstrapEnv(t.TempDir(), nil))
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 1)
	require.Contains(t, cfg.Clusters, replikator.DefaultClusterName)

	// $KUBECONFIG env fallback configures default both alone and alongside named clusters.
	cfg, err = replikator.Bootstrap(nil, testBootstrapEnv(t.TempDir(), map[string]string{"KUBECONFIG": kubeA}))
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 1)
	require.Contains(t, cfg.Clusters, replikator.DefaultClusterName)

	cfg, err = replikator.Bootstrap(
		[]string{"-kubeconfig", "cluster-b=" + kubeB},
		testBootstrapEnv(t.TempDir(), map[string]string{"KUBECONFIG": kubeA}),
	)
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 2)
	require.Contains(t, cfg.Clusters, replikator.DefaultClusterName)
	require.Contains(t, cfg.Clusters, "cluster-b")

	// Without ~/.kube/config, named cluster works without error and omits default.
	emptyHome := t.TempDir()
	cfg, err = replikator.Bootstrap([]string{"-kubeconfig", "cluster-b=" + kubeB}, testBootstrapEnv(emptyHome, nil))
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 1)
	require.Contains(t, cfg.Clusters, "cluster-b")

	// With valid ~/.kube/config, default is auto-registered alongside named clusters.
	homeWithKube := t.TempDir()
	writeTestKubeconfig(t, homeWithKube, ".kube/config", "https://127.0.0.1:4")
	cfg, err = replikator.Bootstrap([]string{"-kubeconfig", "cluster-b=" + kubeB}, testBootstrapEnv(homeWithKube, nil))
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 2)
	require.Contains(t, cfg.Clusters, replikator.DefaultClusterName)
	require.Contains(t, cfg.Clusters, "cluster-b")

	// With broken ~/.kube/config (implicit default), explicit named cluster still boots cleanly.
	homeWithBrokenKube := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(homeWithBrokenKube, ".kube"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(homeWithBrokenKube, ".kube", "config"), []byte(":::broken"), 0o644))
	cfg, err = replikator.Bootstrap([]string{"-kubeconfig", "cluster-b=" + kubeB}, testBootstrapEnv(homeWithBrokenKube, nil))
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 1)
	require.Contains(t, cfg.Clusters, "cluster-b")

	// Implicit broken in-cluster default (e.g. automountServiceAccountToken=false) is skipped when named cluster is explicit.
	cfg, err = replikator.Bootstrap(
		[]string{"-kubeconfig", "cluster-b=" + kubeB},
		testBootstrapEnv(emptyHome, map[string]string{"KUBERNETES_SERVICE_HOST": "10.0.0.1"}),
	)
	require.NoError(t, err)
	require.Len(t, cfg.Clusters, 1)
	require.Contains(t, cfg.Clusters, "cluster-b")
}

func TestBootstrapRejectsInvalidFlagsAndMissingExplicitKubeconfig(t *testing.T) {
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
		{"-kubeconfig", ""},
		{"-kubeconfig", "=" + kubeA},
		{"-kubeconfig", "cluster-b="},
		{"-kubeconfig", "-bad=" + kubeA},
		{"-kubeconfig", "bad name=" + kubeA},
		{"-kubeconfig", kubeA, "-kubeconfig", kubeA},
		{"-kubeconfig", kubeA, "-kubeconfig", "default=" + kubeA},
		{"-kubeconfig", "cluster-b=" + kubeA, "-kubeconfig", "cluster-b=" + kubeA},
		{"-kubeconfig", "cluster-b=" + filepath.Join(dir, "missing")},
	} {
		_, err = replikator.Bootstrap(args, env)
		require.Error(t, err, "args: %v", args)
	}

	// Failing in-cluster default is fatal when no explicit --kubeconfig was provided.
	_, err = replikator.Bootstrap(nil, testBootstrapEnv(t.TempDir(), map[string]string{
		"KUBERNETES_SERVICE_HOST": "10.0.0.1",
	}))
	require.Error(t, err)
	require.Contains(t, err.Error(), `cluster "default"`)
}
