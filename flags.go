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

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Kubeconfig describes how to connect to one Kubernetes cluster.
type Kubeconfig struct {
	Path      string
	InCluster bool
}

// Flags is the parsed command line.
type Flags struct {
	Conf        string
	Kubeconfigs map[string]Kubeconfig
}

// ParseFlags parses os.Args.
func ParseFlags() (Flags, error) {
	return parseFlags(os.Args[1:], os.Stderr)
}

func parseFlags(args []string, output io.Writer) (Flags, error) {
	flags := Flags{
		Kubeconfigs: map[string]Kubeconfig{},
	}
	fs := flag.NewFlagSet("replikator", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: replikator [flags]\n\nReplicate Kubernetes resources across namespaces and clusters.\n\n")
		fs.PrintDefaults()
	}
	explicitCount := 0
	fs.Func("kubeconfig", "(optional) path to kubeconfig file, or name=path for a named cluster (repeatable)", func(val string) error {
		name, path, err := parseKubeconfigFlag(val)
		if err != nil {
			return err
		}
		if _, exists := flags.Kubeconfigs[name]; exists {
			return fmt.Errorf("duplicate kubeconfig for cluster %q", name)
		}
		flags.Kubeconfigs[name] = Kubeconfig{Path: path}
		explicitCount++
		return nil
	})
	fs.StringVar(&flags.Conf, "conf", ".", "path to the configuration directory")
	if err := fs.Parse(args); err != nil {
		return Flags{}, err
	}

	expandedConf := strings.TrimSpace(os.ExpandEnv(flags.Conf))
	if expandedConf == "" {
		return Flags{}, errors.New("conf is required")
	}
	flags.Conf = filepath.Clean(expandedConf)

	if _, hasDefault := flags.Kubeconfigs[DefaultClusterName]; !hasDefault {
		switch {
		case os.Getenv("KUBERNETES_SERVICE_HOST") != "":
			flags.Kubeconfigs[DefaultClusterName] = Kubeconfig{InCluster: true}
		case strings.TrimSpace(os.Getenv("KUBECONFIG")) != "":
			flags.Kubeconfigs[DefaultClusterName] = Kubeconfig{Path: filepath.Clean(strings.TrimSpace(os.Getenv("KUBECONFIG")))}
		default:
			home, err := os.UserHomeDir()
			if err != nil || home == "" {
				if explicitCount == 0 {
					return Flags{}, errors.New("kubeconfig is required")
				}
				break
			}
			defaultPath := filepath.Join(home, ".kube", "config")
			if explicitCount == 0 {
				flags.Kubeconfigs[DefaultClusterName] = Kubeconfig{Path: defaultPath}
			} else if info, statErr := os.Stat(defaultPath); statErr == nil && !info.IsDir() {
				flags.Kubeconfigs[DefaultClusterName] = Kubeconfig{Path: defaultPath}
			}
		}
	}
	return flags, nil
}

func parseKubeconfigFlag(raw string) (string, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", errors.New("kubeconfig is required")
	}
	name := DefaultClusterName
	path := raw
	if idx := strings.IndexByte(raw, '='); idx >= 0 && !strings.ContainsAny(raw[:idx], `/\`) {
		name = strings.TrimSpace(raw[:idx])
		path = strings.TrimSpace(raw[idx+1:])
		if name == "" {
			return "", "", fmt.Errorf("invalid kubeconfig %q: cluster name is required", raw)
		}
		if err := validateClusterName("kubeconfig cluster", name); err != nil {
			return "", "", err
		}
	}
	path = strings.TrimSpace(os.ExpandEnv(path))
	if path == "" {
		return "", "", fmt.Errorf("invalid kubeconfig %q: path is required", raw)
	}
	return name, filepath.Clean(path), nil
}

func (kc Kubeconfig) restConfig() (*rest.Config, error) {
	var (
		conf *rest.Config
		err  error
	)
	if kc.InCluster {
		conf, err = rest.InClusterConfig()
	} else {
		conf, err = clientcmd.BuildConfigFromFlags("", kc.Path)
	}
	if err != nil {
		return nil, fmt.Errorf("kubernetes config: %w", err)
	}
	// Leave Timeout unset. A request timeout also aborts long-lived watches.
	conf.UserAgent = "replikator"
	return conf, nil
}

// CreateKubernetesClients builds typed and dynamic clients for every configured cluster.
func (flags Flags) CreateKubernetesClients() (map[string]ClusterClient, error) {
	if len(flags.Kubeconfigs) == 0 {
		return nil, errors.New("no kubeconfig configured")
	}
	names := make([]string, 0, len(flags.Kubeconfigs))
	for name := range flags.Kubeconfigs {
		names = append(names, name)
	}
	sort.Strings(names)

	clients := make(map[string]ClusterClient, len(names))
	for _, name := range names {
		conf, err := flags.Kubeconfigs[name].restConfig()
		if err != nil {
			return nil, fmt.Errorf("cluster %q: %w", name, err)
		}
		client, err := kubernetes.NewForConfig(conf)
		if err != nil {
			return nil, fmt.Errorf("cluster %q kubernetes client: %w", name, err)
		}
		dynClient, err := dynamic.NewForConfig(conf)
		if err != nil {
			return nil, fmt.Errorf("cluster %q dynamic client: %w", name, err)
		}
		clients[name] = ClusterClient{
			Client:        client,
			DynamicClient: dynClient,
		}
	}
	return clients, nil
}
