package replikator

import (
	"context"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

// RunOptions controls the configuration supervisor and its sessions.
type RunOptions struct {
	// Clusters maps configured cluster names to their Cluster adapters.
	Clusters map[string]Cluster
	// DefaultNamespace is used when source.cluster is "default" and source.namespace is omitted.
	DefaultNamespace string
	// PollInterval is how often the configuration directory is checked. Zero defaults to 10s.
	PollInterval time.Duration
	// SessionOptions configures sync and watch intervals for spawned sessions.
	SessionOptions
}

func (o RunOptions) pollInterval() time.Duration {
	if o.PollInterval > 0 {
		return o.PollInterval
	}
	return defaultPollInterval
}

func (o RunOptions) configOptions() ConfigOptions {
	return ConfigOptions{
		Clusters:         o.Clusters,
		DefaultNamespace: o.DefaultNamespace,
	}
}

// Run loads tasks from dir and replicates until ctx is cancelled.
// When the directory changes, tasks are replaced. A reload that fails to parse or validate
// leaves the previous tasks running.
func Run(ctx context.Context, dir string, opts RunOptions) error {
	snap, err := LoadConfig(dir, opts.configOptions())
	if err != nil {
		return err
	}
	sessions, err := buildSessions(snap.Tasks, opts.SessionOptions)
	if err != nil {
		return err
	}
	digest := snap.Digest
	logrus.WithField("count", len(sessions)).WithField("digest", digest).Info("tasks loaded")

	// The deferred shutdown reads these variables after they are reassigned on reload.
	cancel, done := startSessions(ctx, sessions)
	defer func() {
		cancel()
		<-done
	}()

	ticker := time.NewTicker(opts.pollInterval())
	defer ticker.Stop()

	var lastReloadErr string
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}

		next, changed, err := ReloadConfig(dir, digest, opts.configOptions())
		if err != nil {
			if msg := err.Error(); msg != lastReloadErr {
				logrus.WithError(err).Error("failed to reload task definitions; keeping previous tasks")
				lastReloadErr = msg
			}
			continue
		}
		lastReloadErr = ""
		if !changed {
			continue
		}

		nextSessions, err := buildSessions(next.Tasks, opts.SessionOptions)
		if err != nil {
			if msg := err.Error(); msg != lastReloadErr {
				logrus.WithError(err).Error("failed to build sessions; keeping previous tasks")
				lastReloadErr = msg
			}
			continue
		}
		digest = next.Digest
		logrus.WithField("count", len(nextSessions)).WithField("digest", digest).Info("tasks reloaded")

		cancel()
		<-done
		if ctx.Err() != nil {
			return nil
		}
		cancel, done = startSessions(ctx, nextSessions)
	}
}

func buildSessions(tasks []*Task, opts SessionOptions) ([]*Session, error) {
	sessions := make([]*Session, 0, len(tasks))
	for _, task := range tasks {
		session, err := NewSession(task, opts)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, session)
	}
	return sessions, nil
}

func startSessions(ctx context.Context, sessions []*Session) (context.CancelFunc, <-chan struct{}) {
	taskCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for _, session := range sessions {
			wg.Add(1)
			go func() {
				defer wg.Done()
				session.Run(taskCtx)
			}()
		}
		wg.Wait()
	}()
	return cancel, done
}
