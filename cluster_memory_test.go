package replikator_test

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/yankeguo/replikator"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var secretGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

type resourceKey struct {
	gvr       schema.GroupVersionResource
	namespace string
	name      string
}

type resWatchSub struct {
	gvr       schema.GroupVersionResource
	namespace string
	name      string
	ch        chan replikator.ResourceEvent
	closed    bool
}

type nsWatchSub struct {
	ch     chan replikator.NamespaceEvent
	closed bool
}

// memoryCluster is an in-memory adapter implementing replikator.Cluster for deterministic black-box tests.
type memoryCluster struct {
	mu             sync.Mutex
	namespaces     map[string]struct{}
	resources      map[resourceKey]*unstructured.Unstructured
	applyErrByNS   map[string]error
	applyCount     int
	getCount       int
	listNSCount    int
	resWatchStarts int
	nsWatchStarts  int
	resSubs        []*resWatchSub
	nsSubs         []*nsWatchSub
	changeCh       chan struct{}
}

func newMemoryCluster(namespaces ...string) *memoryCluster {
	c := &memoryCluster{
		namespaces:   map[string]struct{}{},
		resources:    map[resourceKey]*unstructured.Unstructured{},
		applyErrByNS: map[string]error{},
		changeCh:     make(chan struct{}, 1),
	}
	for _, ns := range namespaces {
		c.namespaces[ns] = struct{}{}
	}
	return c
}

func (c *memoryCluster) signalLocked() {
	select {
	case c.changeCh <- struct{}{}:
	default:
	}
}

func (c *memoryCluster) waitUntil(t *testing.T, timeout time.Duration, pred func() bool) {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		if pred() {
			return
		}
		select {
		case <-c.changeCh:
		case <-deadline.C:
			t.Fatal("timed out waiting for cluster condition")
		}
	}
}

func (c *memoryCluster) SeedResource(gvr schema.GroupVersionResource, obj *unstructured.Unstructured) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resources[resourceKey{gvr: gvr, namespace: obj.GetNamespace(), name: obj.GetName()}] = obj.DeepCopy()
	c.signalLocked()
}

func (c *memoryCluster) PutResource(gvr schema.GroupVersionResource, obj *unstructured.Unstructured) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := resourceKey{gvr: gvr, namespace: obj.GetNamespace(), name: obj.GetName()}
	_, existed := c.resources[key]
	c.resources[key] = obj.DeepCopy()
	evType := replikator.ResourceAdded
	if existed {
		evType = replikator.ResourceModified
	}
	c.broadcastResLocked(gvr, obj.GetNamespace(), obj.GetName(), replikator.ResourceEvent{
		Type: evType,
		Name: obj.GetName(),
	})
	c.signalLocked()
}

func (c *memoryCluster) RemoveResource(gvr schema.GroupVersionResource, namespace, name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.resources, resourceKey{gvr: gvr, namespace: namespace, name: name})
	c.broadcastResLocked(gvr, namespace, name, replikator.ResourceEvent{
		Type: replikator.ResourceDeleted,
		Name: name,
	})
	c.signalLocked()
}

// DeleteStoredResource removes an object silently without emitting a watch event (simulates external replica deletion).
func (c *memoryCluster) DeleteStoredResource(gvr schema.GroupVersionResource, namespace, name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.resources, resourceKey{gvr: gvr, namespace: namespace, name: name})
	c.signalLocked()
}

func (c *memoryCluster) AddNamespace(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.namespaces[name] = struct{}{}
	c.broadcastNSLocked(replikator.NamespaceEvent{
		Type: replikator.NamespaceAdded,
		Name: name,
	})
	c.signalLocked()
}

func (c *memoryCluster) RemoveNamespace(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.namespaces, name)
	c.broadcastNSLocked(replikator.NamespaceEvent{
		Type: replikator.NamespaceDeleted,
		Name: name,
	})
	c.signalLocked()
}

func (c *memoryCluster) SetApplyError(namespace string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		delete(c.applyErrByNS, namespace)
	} else {
		c.applyErrByNS[namespace] = err
	}
}

func (c *memoryCluster) StoredResource(gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	obj, ok := c.resources[resourceKey{gvr: gvr, namespace: namespace, name: name}]
	if !ok {
		return nil, false
	}
	return obj.DeepCopy(), true
}

func (c *memoryCluster) ApplyCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.applyCount
}

func (c *memoryCluster) GetCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.getCount
}

func (c *memoryCluster) ListNSCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.listNSCount
}

func (c *memoryCluster) WatchStarts() (resStarts, nsStarts int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.resWatchStarts, c.nsWatchStarts
}

func (c *memoryCluster) CloseResourceWatches() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, sub := range c.resSubs {
		if !sub.closed {
			sub.closed = true
			close(sub.ch)
		}
	}
	c.resSubs = nil
}

func (c *memoryCluster) FailNamespaceWatches(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, sub := range c.nsSubs {
		if !sub.closed {
			sub.ch <- replikator.NamespaceEvent{Type: replikator.NamespaceError, Err: err}
			sub.closed = true
			close(sub.ch)
		}
	}
	c.nsSubs = nil
}

func (c *memoryCluster) broadcastResLocked(gvr schema.GroupVersionResource, namespace, name string, ev replikator.ResourceEvent) {
	for _, sub := range c.resSubs {
		if sub.closed || sub.gvr != gvr || sub.namespace != namespace || sub.name != name {
			continue
		}
		sub.ch <- ev
	}
}

func (c *memoryCluster) broadcastNSLocked(ev replikator.NamespaceEvent) {
	for _, sub := range c.nsSubs {
		if sub.closed {
			continue
		}
		sub.ch <- ev
	}
}

func (c *memoryCluster) GetResource(_ context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getCount++
	c.signalLocked()
	obj, ok := c.resources[resourceKey{gvr: gvr, namespace: namespace, name: name}]
	if !ok {
		return nil, replikator.ErrResourceNotFound
	}
	return obj.DeepCopy(), nil
}

func (c *memoryCluster) ApplyResource(_ context.Context, gvr schema.GroupVersionResource, namespace, name string, obj *unstructured.Unstructured) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err, ok := c.applyErrByNS[namespace]; ok {
		c.signalLocked()
		return err
	}
	c.applyCount++
	c.resources[resourceKey{gvr: gvr, namespace: namespace, name: name}] = obj.DeepCopy()
	c.signalLocked()
	return nil
}

func (c *memoryCluster) DeleteResource(_ context.Context, gvr schema.GroupVersionResource, namespace, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.resources, resourceKey{gvr: gvr, namespace: namespace, name: name})
	c.signalLocked()
	return nil
}

func (c *memoryCluster) ListActiveNamespaces(_ context.Context) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listNSCount++
	names := make([]string, 0, len(c.namespaces))
	for ns := range c.namespaces {
		names = append(names, ns)
	}
	sort.Strings(names)
	return names, nil
}

func (c *memoryCluster) WatchResource(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (<-chan replikator.ResourceEvent, error) {
	sub := &resWatchSub{
		gvr:       gvr,
		namespace: namespace,
		name:      name,
		ch:        make(chan replikator.ResourceEvent, 32),
	}
	c.mu.Lock()
	c.resWatchStarts++
	c.resSubs = append(c.resSubs, sub)
	c.signalLocked()
	c.mu.Unlock()

	go func() {
		<-ctx.Done()
		c.mu.Lock()
		if !sub.closed {
			sub.closed = true
			close(sub.ch)
		}
		c.mu.Unlock()
	}()
	return sub.ch, nil
}

func (c *memoryCluster) WatchNamespaces(ctx context.Context) ([]string, <-chan replikator.NamespaceEvent, error) {
	sub := &nsWatchSub{
		ch: make(chan replikator.NamespaceEvent, 32),
	}
	c.mu.Lock()
	c.nsWatchStarts++
	initial := make([]string, 0, len(c.namespaces))
	for ns := range c.namespaces {
		initial = append(initial, ns)
	}
	sort.Strings(initial)
	c.nsSubs = append(c.nsSubs, sub)
	c.signalLocked()
	c.mu.Unlock()

	go func() {
		<-ctx.Done()
		c.mu.Lock()
		if !sub.closed {
			sub.closed = true
			close(sub.ch)
		}
		c.mu.Unlock()
	}()
	return initial, sub.ch, nil
}

func testSecret(namespace, name, token string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":              name,
			"namespace":         namespace,
			"uid":               "uid-1",
			"resourceVersion":   "7",
			"labels":            map[string]any{"app": "demo"},
			"annotations":       map[string]any{"note": "keep"},
			"managedFields":     []any{map[string]any{"manager": "kubectl"}},
			"ownerReferences":   []any{map[string]any{"name": "owner"}},
			"creationTimestamp": "2020-01-01T00:00:00Z",
		},
		"type":   "Opaque",
		"data":   map[string]any{"token": token},
		"status": map[string]any{"phase": "Ready"},
	}}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "Secret"})
	return obj
}
