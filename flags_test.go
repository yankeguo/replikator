package replikator

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseFlags(t *testing.T) {
	t.Setenv("MY_CONF", "/data/conf")
	t.Setenv("MY_KUBE_DIR", "/etc/kubeconfigs")
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("KUBECONFIG", "/should/not/use")

	flags, err := parseFlags([]string{"-conf", "$MY_CONF", "-kubeconfig", "/tmp/kube"}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, "/data/conf", flags.Conf)
	require.Equal(t, map[string]Kubeconfig{
		DefaultClusterName: {Path: "/tmp/kube"},
	}, flags.Kubeconfigs)

	flags, err = parseFlags(nil, io.Discard)
	require.NoError(t, err)
	require.Equal(t, ".", flags.Conf)
	require.Equal(t, map[string]Kubeconfig{
		DefaultClusterName: {InCluster: true},
	}, flags.Kubeconfigs)

	// Named kubeconfig in-cluster still registers default as implicit in-cluster.
	flags, err = parseFlags([]string{"-kubeconfig", "cluster-b=$MY_KUBE_DIR/cluster-b"}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, map[string]Kubeconfig{
		DefaultClusterName: {InCluster: true, implicit: true},
		"cluster-b":        {Path: "/etc/kubeconfigs/cluster-b"},
	}, flags.Kubeconfigs)

	// Multiple kubeconfigs including explicit default.
	flags, err = parseFlags([]string{
		"-kubeconfig", "default=/tmp/a",
		"-kubeconfig", "cluster-b=/tmp/b",
		"-kubeconfig", "cluster_c.1=/tmp/c",
	}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, map[string]Kubeconfig{
		DefaultClusterName: {Path: "/tmp/a"},
		"cluster-b":        {Path: "/tmp/b"},
		"cluster_c.1":      {Path: "/tmp/c"},
	}, flags.Kubeconfigs)

	// Path containing '=' is treated as default cluster path, not name=path.
	flags, err = parseFlags([]string{"-kubeconfig", "/tmp/dir=1/kubeconfig"}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, map[string]Kubeconfig{
		DefaultClusterName: {Path: "/tmp/dir=1/kubeconfig"},
	}, flags.Kubeconfigs)

	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	flags, err = parseFlags(nil, io.Discard)
	require.NoError(t, err)
	require.Equal(t, map[string]Kubeconfig{
		DefaultClusterName: {Path: "/should/not/use"},
	}, flags.Kubeconfigs)

	flags, err = parseFlags([]string{"-kubeconfig", "cluster-b=/tmp/b"}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, map[string]Kubeconfig{
		DefaultClusterName: {Path: "/should/not/use", implicit: true},
		"cluster-b":        {Path: "/tmp/b"},
	}, flags.Kubeconfigs)

	t.Setenv("KUBECONFIG", "")
	emptyHome := t.TempDir()
	t.Setenv("HOME", emptyHome)
	flags, err = parseFlags(nil, io.Discard)
	require.NoError(t, err)
	require.Equal(t, map[string]Kubeconfig{
		DefaultClusterName: {Path: filepath.Join(emptyHome, ".kube", "config")},
	}, flags.Kubeconfigs)

	// Without ~/.kube/config, named kubeconfigs do not add a missing default cluster.
	flags, err = parseFlags([]string{"-kubeconfig", "cluster-b=/tmp/b"}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, map[string]Kubeconfig{
		"cluster-b": {Path: "/tmp/b"},
	}, flags.Kubeconfigs)

	// When ~/.kube/config exists, it is also registered as implicit default.
	require.NoError(t, os.MkdirAll(filepath.Join(emptyHome, ".kube"), 0o755))
	defaultFile := filepath.Join(emptyHome, ".kube", "config")
	require.NoError(t, os.WriteFile(defaultFile, []byte("apiVersion: v1\n"), 0o644))
	flags, err = parseFlags([]string{"-kubeconfig", "cluster-b=/tmp/b"}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, map[string]Kubeconfig{
		DefaultClusterName: {Path: defaultFile, implicit: true},
		"cluster-b":        {Path: "/tmp/b"},
	}, flags.Kubeconfigs)

	_, err = parseFlags([]string{"-h"}, io.Discard)
	require.ErrorIs(t, err, flag.ErrHelp)

	_, err = parseFlags([]string{"-conf", ""}, io.Discard)
	require.Error(t, err)
	_, err = parseFlags([]string{"-unknown"}, io.Discard)
	require.Error(t, err)

	// Invalid kubeconfig forms and duplicates.
	for _, args := range [][]string{
		{"-kubeconfig", ""},
		{"-kubeconfig", "=/tmp/a"},
		{"-kubeconfig", "cluster-b="},
		{"-kubeconfig", "-bad=/tmp/a"},
		{"-kubeconfig", "bad name=/tmp/a"},
		{"-kubeconfig", "/tmp/a", "-kubeconfig", "/tmp/b"},
		{"-kubeconfig", "/tmp/a", "-kubeconfig", "default=/tmp/b"},
		{"-kubeconfig", "cluster-b=/tmp/a", "-kubeconfig", "cluster-b=/tmp/b"},
	} {
		_, err = parseFlags(args, io.Discard)
		require.Error(t, err, "args: %v", args)
	}
}

func writeTestKubeconfig(t *testing.T, dir, filename, server string) string {
	t.Helper()
	path := filepath.Join(dir, filename)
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

func TestRESTConfig(t *testing.T) {
	dir := t.TempDir()
	pathA := writeTestKubeconfig(t, dir, "kube-a", "https://127.0.0.1:1")
	pathB := writeTestKubeconfig(t, dir, "kube-b", "https://127.0.0.1:2")

	kc := Kubeconfig{Path: pathA}
	conf, err := kc.restConfig()
	require.NoError(t, err)
	require.Equal(t, "replikator", conf.UserAgent)
	require.Equal(t, "https://127.0.0.1:1", conf.Host)
	require.Zero(t, conf.Timeout)

	flags := Flags{
		Kubeconfigs: map[string]Kubeconfig{
			DefaultClusterName: {Path: pathA},
			"cluster-b":        {Path: pathB},
		},
	}
	clients, err := flags.CreateKubernetesClients()
	require.NoError(t, err)
	require.Len(t, clients, 2)
	require.NotNil(t, clients[DefaultClusterName].Client)
	require.NotNil(t, clients[DefaultClusterName].DynamicClient)
	require.NotNil(t, clients["cluster-b"].Client)
	require.NotNil(t, clients["cluster-b"].DynamicClient)

	_, err = (Flags{}).CreateKubernetesClients()
	require.Error(t, err)

	badFlags := Flags{
		Kubeconfigs: map[string]Kubeconfig{
			"cluster-b": {Path: filepath.Join(dir, "missing")},
		},
	}
	_, err = badFlags.CreateKubernetesClients()
	require.Error(t, err)
	require.Contains(t, err.Error(), `cluster "cluster-b"`)

	// A broken implicit default cluster is skipped when explicit clusters are present.
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	implicitBroken := Flags{
		Kubeconfigs: map[string]Kubeconfig{
			DefaultClusterName: {InCluster: true, implicit: true},
			"cluster-b":        {Path: pathB},
		},
	}
	clients, err = implicitBroken.CreateKubernetesClients()
	require.NoError(t, err)
	require.Len(t, clients, 1)
	require.Contains(t, clients, "cluster-b")
	require.NotContains(t, clients, DefaultClusterName)

	_, err = (Kubeconfig{InCluster: true}).restConfig()
	require.Error(t, err)
}
