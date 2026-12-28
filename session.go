package replikator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// SessionList runs a set of sessions together.
type SessionList []*Session

// Run blocks until every session returns. Each session stops when ctx is cancelled.
func (list SessionList) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, session := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			session.Run(ctx)
		}()
	}
	wg.Wait()
}

// Session replicates one task.
type Session struct {
	task               *Task
	srcDynClient       dynamic.Interface
	dstClient          kubernetes.Interface
	dstDynClient       dynamic.Interface
	log                *logrus.Entry
	versions           map[string]string
	fullSyncInterval   time.Duration
	watchRetryInterval time.Duration
}

func (s *Session) validateClients() error {
	if s.srcDynClient == nil {
		return fmt.Errorf("source cluster %q is not configured", s.task.srcCluster)
	}
	if s.dstClient == nil || s.dstDynClient == nil {
		return fmt.Errorf("target cluster %q is not configured", s.task.dstCluster)
	}
	return nil
}

// Run replicates until ctx is cancelled.
func (s *Session) Run(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	q := newTriggerQueue()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.watchLoop(ctx, q)
	}()

	interval := s.fullSyncInterval
	if interval <= 0 {
		interval = defaultFullSyncInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-q.notify:
		case <-ticker.C:
			q.syncAll(true)
			continue
		}

		req := q.drain()
		if req.empty() {
			continue
		}
		if err := s.reconcile(ctx, req); err != nil {
			if ctx.Err() != nil {
				wg.Wait()
				return
			}
			s.log.WithError(err).Error("task error")
		}
	}
}

func (s *Session) reconcile(ctx context.Context, req reconcileRequest) error {
	for namespace := range req.deleted {
		delete(s.versions, namespace)
	}
	if !req.all && len(req.names) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.validateClients(); err != nil {
		return err
	}

	src, err := s.fetchResource(ctx)
	if apierrors.IsNotFound(err) {
		s.log.Info("source missing; deleting managed replicas")
		return s.deleteReplicas(ctx)
	}
	if err != nil {
		return fmt.Errorf("fetch source: %w", err)
	}

	fingerprint, err := sourceFingerprint(src, s.task.srcNamespace, s.task.srcName)
	if err != nil {
		return fmt.Errorf("fingerprint source: %w", err)
	}

	namespaces, err := s.destinationNamespaces(ctx, req)
	if err != nil {
		return err
	}

	if req.all {
		active := make(map[string]struct{}, len(namespaces))
		for _, namespace := range namespaces {
			active[namespace] = struct{}{}
		}
		for namespace := range s.versions {
			if _, ok := active[namespace]; !ok {
				delete(s.versions, namespace)
			}
		}
	}

	var (
		base *unstructured.Unstructured
		errs []error
	)
	for _, namespace := range namespaces {
		if err := ctx.Err(); err != nil {
			return err
		}
		dst := s.task.dstCluster + ":" + namespace + "/" + s.task.dstName
		if !req.forces(namespace) && s.versions[namespace] == fingerprint {
			s.log.WithField("dst", dst).Debug("unchanged")
			continue
		}
		if base == nil {
			base, err = s.prepareReplicaBase(src)
			if err != nil {
				return err
			}
		}
		if err := s.replicateOne(ctx, base, src.GetResourceVersion(), namespace); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", dst, err))
			continue
		}
		s.versions[namespace] = fingerprint
	}
	return errors.Join(errs...)
}

func (s *Session) destinationNamespaces(ctx context.Context, req reconcileRequest) ([]string, error) {
	if req.all {
		return s.listDestinationNamespaces(ctx)
	}
	namespaces := make([]string, 0, len(req.names))
	for namespace := range req.names {
		if (s.task.sameCluster() && namespace == s.task.srcNamespace) || !s.task.dstNamespace.MatchString(namespace) {
			continue
		}
		namespaces = append(namespaces, namespace)
	}
	sort.Strings(namespaces)
	return namespaces, nil
}

func (s *Session) listDestinationNamespaces(ctx context.Context) ([]string, error) {
	list, err := s.dstClient.CoreV1().Namespaces().List(ctx, metaV1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list namespaces: %w", err)
	}
	namespaces := make([]string, 0, len(list.Items))
	for _, namespace := range list.Items {
		if s.task.sameCluster() && namespace.Name == s.task.srcNamespace {
			continue
		}
		if namespace.DeletionTimestamp != nil || namespace.Status.Phase == corev1.NamespaceTerminating {
			continue
		}
		if s.task.dstNamespace.MatchString(namespace.Name) {
			namespaces = append(namespaces, namespace.Name)
		}
	}
	sort.Strings(namespaces)
	return namespaces, nil
}

func (s *Session) fetchResource(ctx context.Context) (*unstructured.Unstructured, error) {
	return s.srcDynClient.Resource(s.task.resource).Namespace(s.task.srcNamespace).Get(ctx, s.task.srcName, metaV1.GetOptions{})
}

func (s *Session) replicateOne(ctx context.Context, base *unstructured.Unstructured, srcResourceVersion, namespace string) error {
	obj := base.DeepCopy()
	obj.SetNamespace(namespace)
	log := s.log.WithField("dst", s.task.dstCluster+":"+namespace+"/"+s.task.dstName).WithField("resourceVersion", srcResourceVersion)
	log.Info("replicating")
	_, err := s.dstDynClient.Resource(s.task.resource).Namespace(namespace).Apply(ctx, s.task.dstName, obj, metaV1.ApplyOptions{
		Force:        true,
		FieldManager: FieldManagerReplikator,
	})
	if err != nil {
		log.WithError(err).Error("replication failed")
		return err
	}
	return nil
}

func (s *Session) prepareReplicaBase(src *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	obj := src.DeepCopy()
	var err error
	obj, err = applyJSONPatch(obj, s.task.jsonpatch)
	if err != nil {
		return nil, fmt.Errorf("jsonpatch: %w", err)
	}
	if s.task.javascript != "" {
		obj, err = applyJavaScript(obj, s.task.javascript)
		if err != nil {
			return nil, fmt.Errorf("javascript: %w", err)
		}
	}
	sanitizeForApply(obj, "", s.task.dstName)
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[AnnotationManaged] = "true"
	annotations[AnnotationSourceCluster] = s.task.srcCluster
	annotations[AnnotationSourceNamespace] = s.task.srcNamespace
	annotations[AnnotationSourceName] = s.task.srcName
	obj.SetAnnotations(annotations)
	return obj, nil
}

func (s *Session) deleteReplicas(ctx context.Context) error {
	namespaces, err := s.listDestinationNamespaces(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, namespace := range namespaces {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.deleteReplica(ctx, namespace); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 {
		s.versions = map[string]string{}
	}
	return errors.Join(errs...)
}

func (s *Session) deleteReplica(ctx context.Context, namespace string) error {
	client := s.dstDynClient.Resource(s.task.resource).Namespace(namespace)
	dst := s.task.dstCluster + ":" + namespace + "/" + s.task.dstName
	obj, err := client.Get(ctx, s.task.dstName, metaV1.GetOptions{})
	if apierrors.IsNotFound(err) {
		delete(s.versions, namespace)
		return nil
	}
	if err != nil {
		return fmt.Errorf("get %s: %w", dst, err)
	}
	if !ownedByTask(obj, s.task) {
		return nil
	}
	if err := client.Delete(ctx, s.task.dstName, metaV1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %s: %w", dst, err)
	}
	delete(s.versions, namespace)
	s.log.WithField("dst", dst).Info("deleted replica")
	return nil
}

func ownedByTask(obj *unstructured.Unstructured, task *Task) bool {
	annotations := obj.GetAnnotations()
	if annotations[AnnotationManaged] != "true" ||
		annotations[AnnotationSourceNamespace] != task.srcNamespace ||
		annotations[AnnotationSourceName] != task.srcName {
		return false
	}
	srcCluster := annotations[AnnotationSourceCluster]
	if srcCluster == "" {
		return task.sameCluster() && task.srcCluster == DefaultClusterName
	}
	return srcCluster == task.srcCluster
}

// sanitizeForApply drops status and identity metadata that must not be copied,
// then pins the replica name and namespace. Modifications run before this so
// patches can still see fields such as status.
func sanitizeForApply(obj *unstructured.Unstructured, namespace, name string) {
	if obj.Object == nil {
		obj.Object = map[string]any{}
	}
	unstructured.RemoveNestedField(obj.Object, "status")
	labels := obj.GetLabels()
	annotations := obj.GetAnnotations()
	obj.Object["metadata"] = map[string]any{}
	obj.SetName(name)
	if namespace != "" {
		obj.SetNamespace(namespace)
	}
	if len(labels) > 0 {
		obj.SetLabels(labels)
	}
	if len(annotations) > 0 {
		obj.SetAnnotations(annotations)
	}
}

func sourceFingerprint(src *unstructured.Unstructured, namespace, name string) (string, error) {
	obj := src.DeepCopy()
	sanitizeForApply(obj, namespace, name)
	buf, err := obj.MarshalJSON()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:]), nil
}
