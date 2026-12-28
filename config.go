package replikator

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v4"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
)

var (
	clusterNamePattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?$`)
	versionPattern     = regexp.MustCompile(`^v[0-9]`)
)

// ResourceRef identifies a single source object in a named cluster.
type ResourceRef struct {
	Cluster   string
	Namespace string
	Name      string
}

// TargetRef describes the target cluster, namespace match pattern, and replica name.
type TargetRef struct {
	Cluster          string
	NamespacePattern string
	Name             string
}

// Task is a validated, cluster-bound replication rule.
type Task struct {
	resource     schema.GroupVersionResource
	src          ResourceRef
	dst          TargetRef
	dstNamespace *regexp.Regexp
	srcCluster   Cluster
	dstCluster   Cluster
	projection   *ReplicaProjection
	origin       string
}

// Resource returns the canonical GroupVersionResource replicated by this task.
func (t *Task) Resource() schema.GroupVersionResource {
	return t.resource
}

// Source returns the task's source cluster, namespace, and object name.
func (t *Task) Source() ResourceRef {
	return t.src
}

// Target returns the task's target cluster, namespace pattern, and replica name.
func (t *Task) Target() TargetRef {
	return t.dst
}

// String returns a stable identity used in logs and duplicate detection.
func (t *Task) String() string {
	resource := t.resource.Resource
	switch {
	case t.resource.Group != "":
		resource = t.resource.Group + "/" + t.resource.Version + "/" + t.resource.Resource
	case t.resource.Version != "" && t.resource.Version != "v1":
		resource = t.resource.Version + "/" + t.resource.Resource
	}
	return fmt.Sprintf("%s %s:%s/%s -> %s:%s/%s",
		resource,
		t.src.Cluster, t.src.Namespace, t.src.Name,
		t.dst.Cluster, t.dst.NamespacePattern, t.dst.Name,
	)
}

func (t *Task) sameCluster() bool {
	return t.src.Cluster == t.dst.Cluster
}

func (t *Task) acceptsNamespace(namespace string) bool {
	if namespace == "" {
		return false
	}
	if t.sameCluster() && namespace == t.src.Namespace {
		return false
	}
	return t.dstNamespace.MatchString(namespace)
}

// ConfigOptions supplies ambient context needed to compile and bind tasks.
type ConfigOptions struct {
	// Clusters maps configured cluster names to their Cluster adapters.
	Clusters map[string]Cluster
	// DefaultNamespace is used when source.cluster is "default" and source.namespace is omitted.
	DefaultNamespace string
}

// ConfigSnapshot holds a directory content digest and its validated, cluster-bound tasks.
type ConfigSnapshot struct {
	Digest string
	Tasks  []*Task
}

// LoadConfig reads, digests, compiles, validates, deduplicates, and binds every task in dir.
func LoadConfig(dir string, opts ConfigOptions) (ConfigSnapshot, error) {
	snap, _, err := ReloadConfig(dir, "", opts)
	return snap, err
}

// ReloadConfig snapshots dir and computes its digest. When prevDigest is non-empty and matches,
// it returns changed=false without decoding YAML. Otherwise it compiles and validates all tasks
// from the exact same in-memory file snapshot.
func ReloadConfig(dir, prevDigest string, opts ConfigOptions) (ConfigSnapshot, bool, error) {
	files, digest, err := readConfigFileSnapshots(dir)
	if err != nil {
		return ConfigSnapshot{}, false, err
	}
	if prevDigest != "" && digest == prevDigest {
		return ConfigSnapshot{Digest: digest}, false, nil
	}

	tasks, err := compileSnapshots(files, opts)
	if err != nil {
		return ConfigSnapshot{}, false, err
	}
	return ConfigSnapshot{
		Digest: digest,
		Tasks:  tasks,
	}, true, nil
}

type configDocument struct {
	Resource string `yaml:"resource"`
	Source   struct {
		Cluster   string `yaml:"cluster"`
		Namespace string `yaml:"namespace"`
		Name      string `yaml:"name"`
	} `yaml:"source"`
	Target struct {
		Cluster   string `yaml:"cluster"`
		Namespace string `yaml:"namespace"`
		Name      string `yaml:"name"`
	} `yaml:"target"`
	Modification struct {
		JSONPatch  []any  `yaml:"jsonpatch"`
		Javascript string `yaml:"javascript"`
	} `yaml:"modification"`

	origin string
}

type configFileSnapshot struct {
	path string
	body []byte
}

func readConfigFileSnapshots(dir string) ([]configFileSnapshot, string, error) {
	files, err := listConfigFiles(dir)
	if err != nil {
		return nil, "", err
	}

	hash := sha256.New()
	snapshots := make([]configFileSnapshot, 0, len(files))
	for _, file := range files {
		buf, err := os.ReadFile(file)
		if err != nil {
			return nil, "", fmt.Errorf("read %s: %w", file, err)
		}
		rel, err := filepath.Rel(dir, file)
		if err != nil {
			rel = file
		}
		fmt.Fprintf(hash, "%s\n%d\n", filepath.ToSlash(rel), len(buf))
		hash.Write(buf)
		hash.Write([]byte{'\n'})
		snapshots = append(snapshots, configFileSnapshot{
			path: file,
			body: buf,
		})
	}
	return snapshots, hex.EncodeToString(hash.Sum(nil)), nil
}

func listConfigFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read config dir %s: %w", dir, err)
	}
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
			continue
		}
		fullPath := filepath.Join(dir, name)
		if entry.Type()&os.ModeSymlink != 0 {
			info, err := os.Stat(fullPath)
			if err != nil {
				return nil, fmt.Errorf("stat %s: %w", fullPath, err)
			}
			if info.IsDir() {
				continue
			}
		}
		files = append(files, fullPath)
	}
	sort.Strings(files)
	return files, nil
}

func compileSnapshots(snapshots []configFileSnapshot, opts ConfigOptions) ([]*Task, error) {
	var docs []configDocument
	for _, snap := range snapshots {
		fileDocs, err := decodeConfigDocuments(snap.path, snap.body)
		if err != nil {
			return nil, err
		}
		docs = append(docs, fileDocs...)
	}

	tasks := make([]*Task, 0, len(docs))
	seen := make(map[string]struct{}, len(docs))
	for _, doc := range docs {
		task, err := doc.compile(opts)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", doc.origin, err)
		}
		id := task.String()
		if _, dup := seen[id]; dup {
			return nil, fmt.Errorf("%s: duplicate task %s", doc.origin, id)
		}
		seen[id] = struct{}{}
		tasks = append(tasks, task)
	}
	return tasks, nil
}

func decodeConfigDocuments(file string, buf []byte) ([]configDocument, error) {
	dec := yaml.NewDecoder(bytes.NewReader(buf))
	var docs []configDocument
	for i := 1; ; i++ {
		var node yaml.Node
		err := dec.Decode(&node)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode %s document %d: %w", file, i, err)
		}
		if isEmptyYAMLDocument(&node) {
			continue
		}
		var doc configDocument
		if err := node.Decode(&doc); err != nil {
			return nil, fmt.Errorf("decode %s document %d: %w", file, i, err)
		}
		doc.origin = fmt.Sprintf("%s document %d", file, i)
		docs = append(docs, doc)
	}
	return docs, nil
}

func isEmptyYAMLDocument(node *yaml.Node) bool {
	n := node
	if n.Kind == yaml.DocumentNode {
		if len(n.Content) == 0 {
			return true
		}
		if len(n.Content) == 1 {
			n = n.Content[0]
		}
	}
	return n.Tag == "!!null" || n.Kind == 0
}

func (doc configDocument) compile(opts ConfigOptions) (*Task, error) {
	resourceStr := strings.TrimSpace(doc.Resource)
	srcClusterName := strings.TrimSpace(doc.Source.Cluster)
	srcNamespace := strings.TrimSpace(doc.Source.Namespace)
	srcName := strings.TrimSpace(doc.Source.Name)
	dstClusterName := strings.TrimSpace(doc.Target.Cluster)
	dstNamespacePattern := strings.TrimSpace(doc.Target.Namespace)
	dstName := strings.TrimSpace(doc.Target.Name)

	resource, err := parseGroupVersionResource(resourceStr)
	if err != nil {
		return nil, err
	}

	if srcClusterName == "" {
		srcClusterName = DefaultClusterName
	}
	if err := validateClusterName("source.cluster", srcClusterName); err != nil {
		return nil, err
	}

	if srcNamespace == "" {
		if srcClusterName == DefaultClusterName {
			srcNamespace = strings.TrimSpace(opts.DefaultNamespace)
		}
		if srcNamespace == "" {
			return nil, errors.New("source.namespace is required")
		}
	}
	if err := validateDNS1123Label("source.namespace", srcNamespace); err != nil {
		return nil, err
	}

	if srcName == "" {
		return nil, errors.New("source.name is required")
	}
	if err := validateDNS1123Subdomain("source.name", srcName); err != nil {
		return nil, err
	}

	if dstClusterName == "" {
		dstClusterName = DefaultClusterName
	}
	if err := validateClusterName("target.cluster", dstClusterName); err != nil {
		return nil, err
	}

	if dstNamespacePattern == "" {
		return nil, errors.New("target.namespace is required")
	}
	pattern, err := regexp.Compile(dstNamespacePattern)
	if err != nil {
		return nil, fmt.Errorf("target.namespace: %w", err)
	}

	if dstName == "" {
		dstName = srcName
	}
	if err := validateDNS1123Subdomain("target.name", dstName); err != nil {
		return nil, err
	}

	projection, err := NewReplicaProjection(ReplicaProjectionSpec{
		SourceCluster:   srcClusterName,
		SourceNamespace: srcNamespace,
		SourceName:      srcName,
		TargetCluster:   dstClusterName,
		TargetName:      dstName,
		JSONPatch:       doc.Modification.JSONPatch,
		JavaScript:      doc.Modification.Javascript,
	})
	if err != nil {
		return nil, err
	}

	srcCluster, ok := opts.Clusters[srcClusterName]
	if !ok || srcCluster == nil {
		return nil, fmt.Errorf("source.cluster %q is not configured", srcClusterName)
	}
	dstCluster, ok := opts.Clusters[dstClusterName]
	if !ok || dstCluster == nil {
		return nil, fmt.Errorf("target.cluster %q is not configured", dstClusterName)
	}

	return &Task{
		resource: resource,
		src: ResourceRef{
			Cluster:   srcClusterName,
			Namespace: srcNamespace,
			Name:      srcName,
		},
		dst: TargetRef{
			Cluster:          dstClusterName,
			NamespacePattern: dstNamespacePattern,
			Name:             dstName,
		},
		dstNamespace: pattern,
		srcCluster:   srcCluster,
		dstCluster:   dstCluster,
		projection:   projection,
		origin:       doc.origin,
	}, nil
}

// parseGroupVersionResource parses a canonical resource string.
// Accepted forms are "secrets", "apps/deployments", "v1beta1/ingresses",
// and "networking.k8s.io/v1/ingresses". A missing version means v1.
func parseGroupVersionResource(s string) (schema.GroupVersionResource, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return schema.GroupVersionResource{}, errors.New("resource is required")
	}

	parts := strings.Split(s, "/")
	for _, part := range parts {
		if strings.TrimSpace(part) == "" {
			return schema.GroupVersionResource{}, fmt.Errorf("invalid resource %q", s)
		}
	}

	var res schema.GroupVersionResource
	switch len(parts) {
	case 1:
		res.Version = "v1"
		res.Resource = parts[0]
	case 2:
		if versionPattern.MatchString(parts[0]) {
			res.Version = parts[0]
		} else {
			res.Group = parts[0]
			res.Version = "v1"
		}
		res.Resource = parts[1]
	case 3:
		if !versionPattern.MatchString(parts[1]) {
			return schema.GroupVersionResource{}, fmt.Errorf("invalid resource %q: version %q", s, parts[1])
		}
		res.Group = parts[0]
		res.Version = parts[1]
		res.Resource = parts[2]
	default:
		return schema.GroupVersionResource{}, fmt.Errorf("invalid resource %q", s)
	}
	return res, nil
}

func validateClusterName(field, value string) error {
	if !clusterNamePattern.MatchString(value) {
		return fmt.Errorf("%s %q: must consist of alphanumeric characters, '-', '_' or '.', and start and end with an alphanumeric character", field, value)
	}
	return nil
}

func validateDNS1123Label(field, value string) error {
	if errs := validation.IsDNS1123Label(value); len(errs) > 0 {
		return fmt.Errorf("%s %q: %s", field, value, errs[0])
	}
	return nil
}

func validateDNS1123Subdomain(field, value string) error {
	if errs := validation.IsDNS1123Subdomain(value); len(errs) > 0 {
		return fmt.Errorf("%s %q: %s", field, value, errs[0])
	}
	return nil
}
