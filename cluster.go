package replikator

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// ErrResourceNotFound is returned by Cluster.GetResource when the object does not exist.
var ErrResourceNotFound = errors.New("resource not found")

// ResourceEventType classifies source resource watch events.
type ResourceEventType int

const (
	ResourceAdded ResourceEventType = iota + 1
	ResourceModified
	ResourceDeleted
	ResourceError
)

// ResourceEvent is emitted by Cluster.WatchResource.
type ResourceEvent struct {
	Type ResourceEventType
	Name string
	Err  error
}

// NamespaceEventType classifies target namespace watch events.
type NamespaceEventType int

const (
	NamespaceAdded NamespaceEventType = iota + 1
	NamespaceDeleted
	NamespaceError
)

// NamespaceEvent is emitted by Cluster.WatchNamespaces.
type NamespaceEvent struct {
	Type NamespaceEventType
	Name string
	Err  error
}

// Cluster is the port at the seam between replication logic and a Kubernetes cluster.
type Cluster interface {
	// GetResource fetches one namespaced resource. Missing objects return ErrResourceNotFound.
	GetResource(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error)
	// ApplyResource writes a replica using server-side apply owned by FieldManagerReplikator.
	ApplyResource(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string, obj *unstructured.Unstructured) error
	// DeleteResource deletes a namespaced resource. Deleting a missing object succeeds with nil.
	DeleteResource(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) error
	// ListActiveNamespaces returns the sorted names of all non-terminating namespaces.
	ListActiveNamespaces(ctx context.Context) ([]string, error)
	// WatchResource streams lifecycle events for a single named resource until ctx is cancelled or the watch ends.
	WatchResource(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (<-chan ResourceEvent, error)
	// WatchNamespaces returns the current sorted active namespaces and streams subsequent namespace changes from that point.
	WatchNamespaces(ctx context.Context) ([]string, <-chan NamespaceEvent, error)
}
