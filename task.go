package replikator

import (
	"fmt"
	"regexp"
	"strconv"
	"sync/atomic"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/sirupsen/logrus"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

var sessionCounter int64

// TaskList is an ordered set of replication tasks.
type TaskList []*Task

// NewSessions builds one session per task. Sessions share the clients in opts.
func (list TaskList) NewSessions(opts TaskOptions) SessionList {
	out := make(SessionList, 0, len(list))
	for _, task := range list {
		out = append(out, task.NewSession(opts))
	}
	return out
}

// ClusterClient holds typed and dynamic clients for one Kubernetes cluster.
type ClusterClient struct {
	Client        kubernetes.Interface
	DynamicClient dynamic.Interface
}

// Task is a compiled replication rule.
type Task struct {
	resource     schema.GroupVersionResource
	srcCluster   string
	srcNamespace string
	srcName      string
	dstCluster   string
	dstNamespace *regexp.Regexp
	dstName      string

	javascript string
	jsonpatch  jsonpatch.Patch

	origin string
}

func (t *Task) sameCluster() bool {
	return t.srcCluster == t.dstCluster
}

func (t *Task) errorPrefix() string {
	if t.origin != "" {
		return t.origin
	}
	return t.String()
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
	pattern := ""
	if t.dstNamespace != nil {
		pattern = t.dstNamespace.String()
	}
	srcCluster := t.srcCluster
	if srcCluster == "" {
		srcCluster = DefaultClusterName
	}
	dstCluster := t.dstCluster
	if dstCluster == "" {
		dstCluster = DefaultClusterName
	}
	return fmt.Sprintf("%s %s:%s/%s -> %s:%s/%s", resource, srcCluster, t.srcNamespace, t.srcName, dstCluster, pattern, t.dstName)
}

// TaskOptions supplies API clients for sessions.
type TaskOptions struct {
	// Client and DynamicClient configure the default cluster when Clusters does not define it.
	Client        kubernetes.Interface
	DynamicClient dynamic.Interface
	// Clusters maps cluster names to their Kubernetes clients.
	Clusters map[string]ClusterClient
}

func (opts TaskOptions) clusterClient(name string) (ClusterClient, bool) {
	if name == "" {
		name = DefaultClusterName
	}
	if c, ok := opts.Clusters[name]; ok {
		return c, c.Client != nil && c.DynamicClient != nil
	}
	if name == DefaultClusterName && (opts.Client != nil || opts.DynamicClient != nil) {
		return ClusterClient{
			Client:        opts.Client,
			DynamicClient: opts.DynamicClient,
		}, opts.Client != nil && opts.DynamicClient != nil
	}
	return ClusterClient{}, false
}

// ValidateTasks checks that every task references configured source and target clusters.
func (opts TaskOptions) ValidateTasks(tasks TaskList) error {
	for _, task := range tasks {
		if _, ok := opts.clusterClient(task.srcCluster); !ok {
			return fmt.Errorf("%s: source.cluster %q is not configured", task.errorPrefix(), task.srcCluster)
		}
		if _, ok := opts.clusterClient(task.dstCluster); !ok {
			return fmt.Errorf("%s: target.cluster %q is not configured", task.errorPrefix(), task.dstCluster)
		}
	}
	return nil
}

// NewSession creates a session that replicates this task until its context is cancelled.
func (t *Task) NewSession(opts TaskOptions) *Session {
	session := strconv.FormatInt(atomic.AddInt64(&sessionCounter, 1), 10)
	src, _ := opts.clusterClient(t.srcCluster)
	dst, _ := opts.clusterClient(t.dstCluster)
	return &Session{
		task:               t,
		srcDynClient:       src.DynamicClient,
		dstClient:          dst.Client,
		dstDynClient:       dst.DynamicClient,
		fullSyncInterval:   defaultFullSyncInterval,
		watchRetryInterval: defaultWatchRetryInterval,
		log: logrus.WithField("res", t.resource.String()).
			WithField("src", t.srcCluster+":"+t.srcNamespace+"/"+t.srcName).
			WithField("dst", t.dstCluster+":"+t.dstNamespace.String()+"/"+t.dstName).
			WithField("session", session),
		versions: map[string]string{},
	}
}
