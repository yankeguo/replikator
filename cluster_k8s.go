package replikator

import (
	"context"
	"fmt"
	"sort"

	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// KubernetesCluster adapts client-go typed and dynamic clients to the Cluster seam.
type KubernetesCluster struct {
	client    kubernetes.Interface
	dynClient dynamic.Interface
}

// NewKubernetesCluster constructs a KubernetesCluster adapter.
func NewKubernetesCluster(client kubernetes.Interface, dynClient dynamic.Interface) (*KubernetesCluster, error) {
	if client == nil || dynClient == nil {
		return nil, fmt.Errorf("kubernetes typed and dynamic clients are required")
	}
	return &KubernetesCluster{
		client:    client,
		dynClient: dynClient,
	}, nil
}

func (c *KubernetesCluster) GetResource(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	obj, err := c.dynClient.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, ErrResourceNotFound
	}
	return obj, err
}

func (c *KubernetesCluster) ApplyResource(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string, obj *unstructured.Unstructured) error {
	_, err := c.dynClient.Resource(gvr).Namespace(namespace).Apply(ctx, name, obj, metav1.ApplyOptions{
		Force:        true,
		FieldManager: FieldManagerReplikator,
	})
	return err
}

func (c *KubernetesCluster) DeleteResource(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) error {
	err := c.dynClient.Resource(gvr).Namespace(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (c *KubernetesCluster) ListActiveNamespaces(ctx context.Context) ([]string, error) {
	list, err := c.client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	return activeNamespaceNames(list.Items), nil
}

func (c *KubernetesCluster) WatchResource(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (<-chan ResourceEvent, error) {
	watcher, err := c.dynClient.Resource(gvr).Namespace(namespace).Watch(ctx, metav1.ListOptions{
		FieldSelector:       fields.OneTermEqualSelector("metadata.name", name).String(),
		AllowWatchBookmarks: true,
	})
	if err != nil {
		return nil, err
	}

	out := make(chan ResourceEvent)
	go func() {
		defer close(out)
		defer watcher.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-watcher.ResultChan():
				if !ok {
					return
				}
				switch ev.Type {
				case watch.Added, watch.Modified, watch.Deleted:
					objName, ok := extractObjectName(ev.Object)
					if !ok {
						logrus.Warn("ignoring resource watch event without metadata.name")
						continue
					}
					var eventType ResourceEventType
					switch ev.Type {
					case watch.Added:
						eventType = ResourceAdded
					case watch.Modified:
						eventType = ResourceModified
					case watch.Deleted:
						eventType = ResourceDeleted
					}
					select {
					case out <- ResourceEvent{Type: eventType, Name: objName}:
					case <-ctx.Done():
						return
					}
				case watch.Bookmark:
					continue
				case watch.Error:
					select {
					case out <- ResourceEvent{Type: ResourceError, Err: watchEventError(ev)}:
					case <-ctx.Done():
					}
					return
				}
			}
		}
	}()
	return out, nil
}

func (c *KubernetesCluster) WatchNamespaces(ctx context.Context) ([]string, <-chan NamespaceEvent, error) {
	nsList, err := c.client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, err
	}
	initial := activeNamespaceNames(nsList.Items)

	watcher, err := c.client.CoreV1().Namespaces().Watch(ctx, metav1.ListOptions{
		ResourceVersion:     nsList.ResourceVersion,
		AllowWatchBookmarks: true,
	})
	if err != nil {
		return nil, nil, err
	}

	out := make(chan NamespaceEvent)
	go func() {
		defer close(out)
		defer watcher.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-watcher.ResultChan():
				if !ok {
					return
				}
				switch ev.Type {
				case watch.Added:
					if isTerminatingObject(ev.Object) {
						continue
					}
					name, ok := extractObjectName(ev.Object)
					if !ok {
						logrus.Warn("ignoring namespace watch event without metadata.name")
						continue
					}
					select {
					case out <- NamespaceEvent{Type: NamespaceAdded, Name: name}:
					case <-ctx.Done():
						return
					}
				case watch.Deleted:
					name, ok := extractObjectName(ev.Object)
					if !ok {
						logrus.Warn("ignoring namespace watch event without metadata.name")
						continue
					}
					select {
					case out <- NamespaceEvent{Type: NamespaceDeleted, Name: name}:
					case <-ctx.Done():
						return
					}
				case watch.Bookmark:
					continue
				case watch.Error:
					select {
					case out <- NamespaceEvent{Type: NamespaceError, Err: watchEventError(ev)}:
					case <-ctx.Done():
					}
					return
				}
			}
		}
	}()
	return initial, out, nil
}

func activeNamespaceNames(items []corev1.Namespace) []string {
	names := make([]string, 0, len(items))
	for _, ns := range items {
		if ns.DeletionTimestamp != nil || ns.Status.Phase == corev1.NamespaceTerminating {
			continue
		}
		names = append(names, ns.Name)
	}
	sort.Strings(names)
	return names
}

func extractObjectName(obj runtime.Object) (string, bool) {
	if obj == nil {
		return "", false
	}
	accessor, err := meta.Accessor(obj)
	if err != nil {
		return "", false
	}
	name := accessor.GetName()
	return name, name != ""
}

func isTerminatingObject(obj runtime.Object) bool {
	if ns, ok := obj.(*corev1.Namespace); ok && ns.Status.Phase == corev1.NamespaceTerminating {
		return true
	}
	if obj == nil {
		return false
	}
	accessor, err := meta.Accessor(obj)
	return err == nil && accessor.GetDeletionTimestamp() != nil
}

func watchEventError(event watch.Event) error {
	if status, ok := event.Object.(*metav1.Status); ok {
		return fmt.Errorf("watch failed: %s: %s", status.Reason, status.Message)
	}
	return fmt.Errorf("watch failed: %v", event.Object)
}
