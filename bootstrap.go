package replikator

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sirupsen/logrus"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const serviceAccountNamespacePath = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// BootstrapEnv supplies process inputs for Bootstrap. Zero fields fall back to the OS environment.
type BootstrapEnv struct {
	Getenv      func(string) string
	UserHomeDir func() (string, error)
	ReadFile    func(string) ([]byte, error)
	Stat        func(string) (os.FileInfo, error)
	Stderr      io.Writer
}

func (e BootstrapEnv) withDefaults() BootstrapEnv {
	if e.Getenv == nil {
		e.Getenv = os.Getenv
	}
	if e.UserHomeDir == nil {
		e.UserHomeDir = os.UserHomeDir
	}
	if e.ReadFile == nil {
		e.ReadFile = os.ReadFile
	}
	if e.Stat == nil {
		e.Stat = os.Stat
	}
	if e.Stderr == nil {
		e.Stderr = os.Stderr
	}
	return e
}

// RuntimeConfig is the validated startup configuration produced by Bootstrap.
type RuntimeConfig struct {
	ConfDir          string
	DefaultNamespace string
	Clusters         map[string]Cluster
}

type kubeconfigSpec struct {
	path      string
	inCluster bool
	implicit  bool
}

// Bootstrap parses CLI arguments, resolves explicit and fallback kubeconfigs, detects the
// in-cluster default namespace when applicable, and builds Kubernetes Cluster adapters.
func Bootstrap(args []string, env BootstrapEnv) (RuntimeConfig, error) {
	env = env.withDefaults()

	confDir, specs, err := parseBootstrapArgs(args, env)
	if err != nil {
		return RuntimeConfig{}, err
	}

	names := make([]string, 0, len(specs))
	for name := range specs {
		names = append(names, name)
	}
	sort.Strings(names)

	clusters := make(map[string]Cluster, len(names))
	defaultInCluster := false
	for _, name := range names {
		spec := specs[name]
		cluster, err := buildKubernetesCluster(spec)
		if err != nil {
			if spec.implicit {
				logrus.WithField("cluster", name).WithError(err).Warn("skipping implicit default cluster")
				continue
			}
			return RuntimeConfig{}, fmt.Errorf("cluster %q: %w", name, err)
		}
		clusters[name] = cluster
		if name == DefaultClusterName && spec.inCluster {
			defaultInCluster = true
		}
	}
	if len(clusters) == 0 {
		return RuntimeConfig{}, errors.New("no kubeconfig configured")
	}

	var defaultNamespace string
	if defaultInCluster {
		if buf, err := env.ReadFile(serviceAccountNamespacePath); err == nil {
			defaultNamespace = strings.TrimSpace(string(buf))
		}
	}

	return RuntimeConfig{
		ConfDir:          confDir,
		DefaultNamespace: defaultNamespace,
		Clusters:         clusters,
	}, nil
}

func parseBootstrapArgs(args []string, env BootstrapEnv) (string, map[string]kubeconfigSpec, error) {
	specs := map[string]kubeconfigSpec{}
	fs := flag.NewFlagSet("replikator", flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: replikator [flags]\n\nReplicate Kubernetes resources across namespaces and clusters.\n\n")
		fs.PrintDefaults()
	}

	var (
		confRaw       string
		kubeconfigRaw string
		cliNamed      = map[string]kubeconfigSpec{}
	)
	fs.StringVar(&confRaw, "conf", ".", "path to the configuration directory")
	fs.StringVar(&kubeconfigRaw, "kubeconfig", "", "(optional) path to the kubeconfig file for the default cluster")
	fs.Func("kubeconfigs", "(optional) comma-separated name=path entries for named clusters (repeatable)", func(val string) error {
		return parseKubeconfigsList(val, env.Getenv, cliNamed)
	})
	if err := fs.Parse(args); err != nil {
		return "", nil, err
	}

	expandedConf := strings.TrimSpace(os.Expand(confRaw, env.Getenv))
	if expandedConf == "" {
		return "", nil, errors.New("conf is required")
	}
	confDir := filepath.Clean(expandedConf)

	// 1. Parse KUBECONFIGS environment variable (lowest priority for named clusters).
	if rawEnv := strings.TrimSpace(env.Getenv("KUBECONFIGS")); rawEnv != "" {
		if err := parseKubeconfigsList(rawEnv, env.Getenv, specs); err != nil {
			return "", nil, fmt.Errorf("KUBECONFIGS: %w", err)
		}
	}

	// 2. Apply --kubeconfigs CLI flags (overrides KUBECONFIGS env entries of the same name).
	for name, spec := range cliNamed {
		specs[name] = spec
	}

	// 3. Apply --kubeconfig CLI flag for the default cluster (conflicts with CLI --kubeconfigs default=...).
	if expandedDefault := strings.TrimSpace(os.Expand(kubeconfigRaw, env.Getenv)); expandedDefault != "" {
		if _, dup := cliNamed[DefaultClusterName]; dup {
			return "", nil, fmt.Errorf("duplicate kubeconfig for cluster %q", DefaultClusterName)
		}
		specs[DefaultClusterName] = kubeconfigSpec{path: filepath.Clean(expandedDefault)}
	}

	explicitCount := len(specs)
	if _, hasDefault := specs[DefaultClusterName]; !hasDefault {
		implicit := explicitCount > 0
		switch {
		case env.Getenv("KUBERNETES_SERVICE_HOST") != "":
			specs[DefaultClusterName] = kubeconfigSpec{inCluster: true, implicit: implicit}
		case strings.TrimSpace(env.Getenv("KUBECONFIG")) != "":
			specs[DefaultClusterName] = kubeconfigSpec{
				path:     filepath.Clean(strings.TrimSpace(env.Getenv("KUBECONFIG"))),
				implicit: implicit,
			}
		default:
			home, err := env.UserHomeDir()
			if err != nil || home == "" {
				if !implicit {
					return "", nil, errors.New("kubeconfig is required")
				}
				break
			}
			defaultPath := filepath.Join(home, ".kube", "config")
			if !implicit {
				specs[DefaultClusterName] = kubeconfigSpec{path: defaultPath}
			} else if info, statErr := env.Stat(defaultPath); statErr == nil && !info.IsDir() {
				specs[DefaultClusterName] = kubeconfigSpec{path: defaultPath, implicit: true}
			}
		}
	}

	return confDir, specs, nil
}

func parseKubeconfigsList(raw string, getenv func(string) string, dst map[string]kubeconfigSpec) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("kubeconfigs entry is required")
	}
	parsed := 0
	for _, entry := range strings.Split(trimmed, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		name, path, err := parseNamedKubeconfig(entry, getenv)
		if err != nil {
			return err
		}
		if _, exists := dst[name]; exists {
			return fmt.Errorf("duplicate kubeconfig for cluster %q", name)
		}
		dst[name] = kubeconfigSpec{path: path}
		parsed++
	}
	if parsed == 0 {
		return errors.New("kubeconfigs entry is required")
	}
	return nil
}

func parseNamedKubeconfig(raw string, getenv func(string) string) (string, string, error) {
	idx := strings.IndexByte(raw, '=')
	if idx < 0 {
		return "", "", fmt.Errorf("invalid kubeconfig %q: expected name=path", raw)
	}
	name := strings.TrimSpace(raw[:idx])
	path := strings.TrimSpace(raw[idx+1:])
	if name == "" {
		return "", "", fmt.Errorf("invalid kubeconfig %q: cluster name is required", raw)
	}
	if err := validateClusterName("kubeconfig cluster", name); err != nil {
		return "", "", err
	}
	path = strings.TrimSpace(os.Expand(path, getenv))
	if path == "" {
		return "", "", fmt.Errorf("invalid kubeconfig %q: path is required", raw)
	}
	return name, filepath.Clean(path), nil
}

func buildKubernetesCluster(spec kubeconfigSpec) (Cluster, error) {
	var (
		conf *rest.Config
		err  error
	)
	if spec.inCluster {
		conf, err = rest.InClusterConfig()
	} else {
		conf, err = clientcmd.BuildConfigFromFlags("", spec.path)
	}
	if err != nil {
		return nil, fmt.Errorf("kubernetes config: %w", err)
	}
	// Leave Timeout unset. A request timeout also aborts long-lived watches.
	conf.UserAgent = "replikator"

	client, err := kubernetes.NewForConfig(conf)
	if err != nil {
		return nil, fmt.Errorf("kubernetes client: %w", err)
	}
	dynClient, err := dynamic.NewForConfig(conf)
	if err != nil {
		return nil, fmt.Errorf("dynamic client: %w", err)
	}
	return NewKubernetesCluster(client, dynClient)
}
