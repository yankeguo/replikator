package replikator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sirupsen/logrus"
)

var (
	sessionCounter int64
	errWatchClosed = errors.New("watch closed")
)

// SessionOptions configures timing for a Session. Zero values use defaults.
type SessionOptions struct {
	FullSyncInterval   time.Duration
	WatchRetryInterval time.Duration
	WatchRestartDelay  time.Duration
}

// Session runs the watch and reconciliation loop for one compiled Task.
type Session struct {
	task               *Task
	log                *logrus.Entry
	versions           map[string]string
	fullSyncInterval   time.Duration
	watchRetryInterval time.Duration
	watchRestartDelay  time.Duration
}

// NewSession constructs a Session for a validated, cluster-bound Task.
func NewSession(task *Task, opts SessionOptions) (*Session, error) {
	if task == nil || task.srcCluster == nil || task.dstCluster == nil || task.projection == nil {
		return nil, errors.New("task with configured source cluster, target cluster, and projection is required")
	}
	fullSync := opts.FullSyncInterval
	if fullSync <= 0 {
		fullSync = defaultFullSyncInterval
	}
	watchRetry := opts.WatchRetryInterval
	if watchRetry <= 0 {
		watchRetry = defaultWatchRetryInterval
	}
	watchRestart := opts.WatchRestartDelay
	if watchRestart <= 0 {
		watchRestart = defaultWatchRestartDelay
	}
	id := strconv.FormatInt(atomic.AddInt64(&sessionCounter, 1), 10)
	return &Session{
		task:               task,
		versions:           map[string]string{},
		fullSyncInterval:   fullSync,
		watchRetryInterval: watchRetry,
		watchRestartDelay:  watchRestart,
		log: logrus.WithField("res", task.resource.String()).
			WithField("src", task.src.Cluster+":"+task.src.Namespace+"/"+task.src.Name).
			WithField("dst", task.dst.Cluster+":"+task.dst.NamespacePattern+"/"+task.dst.Name).
			WithField("session", id),
	}, nil
}

// Run watches the source resource and target namespaces and reconciles until ctx is cancelled.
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

	ticker := time.NewTicker(s.fullSyncInterval)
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

	src, err := s.task.srcCluster.GetResource(ctx, s.task.resource, s.task.src.Namespace, s.task.src.Name)
	if errors.Is(err, ErrResourceNotFound) {
		s.log.Info("source missing; deleting managed replicas")
		return s.deleteReplicas(ctx, req)
	}
	if err != nil {
		return fmt.Errorf("fetch source: %w", err)
	}

	fingerprint, err := s.task.projection.Fingerprint(src)
	if err != nil {
		return fmt.Errorf("fingerprint source: %w", err)
	}

	namespaces, err := s.targetNamespaces(ctx, req)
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
		prepared *PreparedReplica
		errs     []error
	)
	for _, namespace := range namespaces {
		if err := ctx.Err(); err != nil {
			return err
		}
		dst := s.task.dst.Cluster + ":" + namespace + "/" + s.task.dst.Name
		if !req.forces(namespace) && s.versions[namespace] == fingerprint {
			s.log.WithField("dst", dst).Debug("unchanged")
			continue
		}
		if prepared == nil {
			prepared, err = s.task.projection.Prepare(src)
			if err != nil {
				return err
			}
		}
		if err := s.applyReplica(ctx, prepared, src.GetResourceVersion(), namespace); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", dst, err))
			continue
		}
		s.versions[namespace] = fingerprint
	}
	return errors.Join(errs...)
}

func (s *Session) targetNamespaces(ctx context.Context, req reconcileRequest) ([]string, error) {
	if !req.all {
		return s.filterNamespaces(req.names, nil), nil
	}
	if req.snapshot != nil {
		return s.filterSnapshotNamespaces(req.snapshot, req.names, req.deleted), nil
	}
	active, err := s.task.dstCluster.ListActiveNamespaces(ctx)
	if err != nil {
		return nil, fmt.Errorf("list namespaces: %w", err)
	}
	return s.filterSnapshotNamespaces(active, nil, nil), nil
}

func (s *Session) filterNamespaces(names map[string]struct{}, exclude map[string]struct{}) []string {
	out := make([]string, 0, len(names))
	for namespace := range names {
		if _, skip := exclude[namespace]; skip {
			continue
		}
		if s.task.acceptsNamespace(namespace) {
			out = append(out, namespace)
		}
	}
	sort.Strings(out)
	return out
}

func (s *Session) filterSnapshotNamespaces(snapshot []string, extra map[string]struct{}, deleted map[string]struct{}) []string {
	seen := make(map[string]struct{}, len(snapshot)+len(extra))
	for _, namespace := range snapshot {
		if _, skip := deleted[namespace]; skip {
			continue
		}
		seen[namespace] = struct{}{}
	}
	for namespace := range extra {
		seen[namespace] = struct{}{}
	}
	return s.filterNamespaces(seen, nil)
}

func (s *Session) applyReplica(ctx context.Context, prepared *PreparedReplica, srcResourceVersion, namespace string) error {
	obj := prepared.ForNamespace(namespace)
	log := s.log.WithField("dst", s.task.dst.Cluster+":"+namespace+"/"+s.task.dst.Name).WithField("resourceVersion", srcResourceVersion)
	log.Info("replicating")
	if err := s.task.dstCluster.ApplyResource(ctx, s.task.resource, namespace, s.task.dst.Name, obj); err != nil {
		log.WithError(err).Error("replication failed")
		return err
	}
	return nil
}

func (s *Session) deleteReplicas(ctx context.Context, req reconcileRequest) error {
	var (
		namespaces []string
		err        error
	)
	if req.snapshot != nil {
		namespaces = s.filterSnapshotNamespaces(req.snapshot, req.names, req.deleted)
	} else {
		var active []string
		active, err = s.task.dstCluster.ListActiveNamespaces(ctx)
		if err != nil {
			return fmt.Errorf("list namespaces: %w", err)
		}
		namespaces = s.filterSnapshotNamespaces(active, nil, nil)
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
	dst := s.task.dst.Cluster + ":" + namespace + "/" + s.task.dst.Name
	obj, err := s.task.dstCluster.GetResource(ctx, s.task.resource, namespace, s.task.dst.Name)
	if errors.Is(err, ErrResourceNotFound) {
		delete(s.versions, namespace)
		return nil
	}
	if err != nil {
		return fmt.Errorf("get %s: %w", dst, err)
	}
	if !s.task.projection.Owns(obj) {
		return nil
	}
	if err := s.task.dstCluster.DeleteResource(ctx, s.task.resource, namespace, s.task.dst.Name); err != nil {
		return fmt.Errorf("delete %s: %w", dst, err)
	}
	delete(s.versions, namespace)
	s.log.WithField("dst", dst).Info("deleted replica")
	return nil
}

func (s *Session) watchLoop(ctx context.Context, q *triggerQueue) {
	for {
		if ctx.Err() != nil {
			return
		}
		err := s.watchOnce(ctx, q)
		if ctx.Err() != nil {
			return
		}
		delay := s.watchRetryInterval
		if err != nil {
			if errors.Is(err, errWatchClosed) {
				s.log.Debug("watch closed; restarting")
				delay = s.watchRestartDelay
			} else {
				s.log.WithError(err).Error("watch error")
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *Session) watchOnce(ctx context.Context, q *triggerQueue) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	resEvents, err := s.task.srcCluster.WatchResource(watchCtx, s.task.resource, s.task.src.Namespace, s.task.src.Name)
	if err != nil {
		return fmt.Errorf("watch source (%s): %w", s.task.src.Cluster, err)
	}

	initialNamespaces, nsEvents, err := s.task.dstCluster.WatchNamespaces(watchCtx)
	if err != nil {
		return fmt.Errorf("watch namespaces (%s): %w", s.task.dst.Cluster, err)
	}

	// Both watches are live; seed reconciliation from the snapshot returned by WatchNamespaces.
	q.syncSnapshot(initialNamespaces)

	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := s.consumeResourceEvents(watchCtx, resEvents, q); err != nil {
			errCh <- err
			cancel()
		}
	}()
	go func() {
		defer wg.Done()
		if err := s.consumeNamespaceEvents(watchCtx, nsEvents, q); err != nil {
			errCh <- err
			cancel()
		}
	}()
	wg.Wait()

	select {
	case err := <-errCh:
		return err
	default:
	}
	if ctx.Err() != nil {
		return nil
	}
	return errWatchClosed
}

func (s *Session) consumeResourceEvents(ctx context.Context, events <-chan ResourceEvent, q *triggerQueue) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-events:
			if !ok {
				return errWatchClosed
			}
			switch ev.Type {
			case ResourceAdded, ResourceModified:
				if ev.Name == s.task.src.Name {
					q.syncAll(false)
				}
			case ResourceDeleted:
				if ev.Name == s.task.src.Name {
					q.syncAll(true)
				}
			case ResourceError:
				return ev.Err
			}
		}
	}
}

func (s *Session) consumeNamespaceEvents(ctx context.Context, events <-chan NamespaceEvent, q *triggerQueue) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-events:
			if !ok {
				return errWatchClosed
			}
			switch ev.Type {
			case NamespaceAdded:
				if s.task.acceptsNamespace(ev.Name) {
					q.syncNamespace(ev.Name)
				}
			case NamespaceDeleted:
				if ev.Name != "" {
					q.forgetNamespace(ev.Name)
				}
			case NamespaceError:
				return ev.Err
			}
		}
	}
}

// reconcileRequest is a coalesced set of replication triggers internal to Session.
type reconcileRequest struct {
	all      bool
	forceAll bool
	snapshot []string
	names    map[string]struct{}
	deleted  map[string]struct{}
}

func (req reconcileRequest) empty() bool {
	return !req.all && len(req.names) == 0 && len(req.deleted) == 0
}

func (req reconcileRequest) forces(namespace string) bool {
	if req.forceAll {
		return true
	}
	_, ok := req.names[namespace]
	return ok
}

type triggerQueue struct {
	mu       sync.Mutex
	notify   chan struct{}
	all      bool
	forceAll bool
	snapshot []string
	names    map[string]struct{}
	deleted  map[string]struct{}
}

func newTriggerQueue() *triggerQueue {
	return &triggerQueue{notify: make(chan struct{}, 1)}
}

func (q *triggerQueue) signalLocked() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *triggerQueue) syncSnapshot(namespaces []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.all = true
	q.forceAll = true
	if namespaces == nil {
		q.snapshot = []string{}
	} else {
		q.snapshot = slices.Clone(namespaces)
	}
	q.signalLocked()
}

func (q *triggerQueue) syncAll(force bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.all = true
	q.snapshot = nil
	if force {
		q.forceAll = true
	}
	q.signalLocked()
}

func (q *triggerQueue) syncNamespace(namespace string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.names == nil {
		q.names = map[string]struct{}{}
	}
	q.names[namespace] = struct{}{}
	delete(q.deleted, namespace)
	q.signalLocked()
}

func (q *triggerQueue) forgetNamespace(namespace string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.deleted == nil {
		q.deleted = map[string]struct{}{}
	}
	q.deleted[namespace] = struct{}{}
	delete(q.names, namespace)
	q.signalLocked()
}

func (q *triggerQueue) drain() reconcileRequest {
	q.mu.Lock()
	defer q.mu.Unlock()
	req := reconcileRequest{
		all:      q.all,
		forceAll: q.forceAll,
		snapshot: q.snapshot,
		names:    q.names,
		deleted:  q.deleted,
	}
	q.all = false
	q.forceAll = false
	q.snapshot = nil
	q.names = nil
	q.deleted = nil
	return req
}
