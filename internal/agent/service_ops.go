package agent

import (
	"context"
	"log"
	"sync"
	"time"
)

// serviceOps serializes deploys and removals per service slug: a removal cancels
// deploys that are queued or running, and deploys that arrive during a removal
// wait for it. Concurrent deploys do not wait for each other. The zero value is
// ready to use.
type serviceOps struct {
	mu       sync.Mutex
	deploys  map[string]map[*deployRun]struct{}
	removals map[string]chan struct{} // closed when the removal finishes
}

type deployRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// awaitRemoval returns with o.mu held once no removal of slug is running.
func (o *serviceOps) awaitRemoval(ctx context.Context, slug string) error {
	for {
		o.mu.Lock()
		removal, busy := o.removals[slug]
		if !busy {
			return nil
		}
		o.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-removal:
		}
	}
}

// beginDeploy registers a deploy of slug. The returned context is cancelled if
// the service is removed; finish must be called when the deploy has stopped.
func (o *serviceOps) beginDeploy(ctx context.Context, slug string) (context.Context, func(), error) {
	if err := o.awaitRemoval(ctx, slug); err != nil {
		return nil, nil, err
	}
	defer o.mu.Unlock()

	deployCtx, cancel := context.WithCancel(ctx)
	run := &deployRun{cancel: cancel, done: make(chan struct{})}
	if o.deploys == nil {
		o.deploys = make(map[string]map[*deployRun]struct{})
	}
	if o.deploys[slug] == nil {
		o.deploys[slug] = make(map[*deployRun]struct{})
	}
	o.deploys[slug][run] = struct{}{}

	return deployCtx, func() {
		cancel()
		o.mu.Lock()
		delete(o.deploys[slug], run)
		if len(o.deploys[slug]) == 0 {
			delete(o.deploys, slug)
		}
		o.mu.Unlock()
		close(run.done)
	}, nil
}

// beginRemoval cancels every deploy of slug and waits up to deployWait for them
// to stop, so that none can start a container behind the removal's back. The
// returned function must be called when the removal is done.
func (o *serviceOps) beginRemoval(ctx context.Context, slug string, deployWait time.Duration) (func(), error) {
	if err := o.awaitRemoval(ctx, slug); err != nil {
		return nil, err
	}
	removal := make(chan struct{})
	if o.removals == nil {
		o.removals = make(map[string]chan struct{})
	}
	o.removals[slug] = removal
	runs := make([]*deployRun, 0, len(o.deploys[slug]))
	for run := range o.deploys[slug] {
		run.cancel()
		runs = append(runs, run)
	}
	o.mu.Unlock()

	finish := func() {
		o.mu.Lock()
		delete(o.removals, slug)
		o.mu.Unlock()
		close(removal)
	}

	if len(runs) > 0 {
		log.Printf("REMOVE for %s: cancelled %d in-flight deploy(s)", slug, len(runs))
	}
	timeout := time.NewTimer(deployWait)
	defer timeout.Stop()
	for _, run := range runs {
		select {
		case <-run.done:
		case <-timeout.C:
			// Its context is dead, so its Docker calls fail from here on.
			log.Printf("REMOVE for %s: deploy did not stop within %s, removing anyway", slug, deployWait)
			return finish, nil
		case <-ctx.Done():
			finish()
			return nil, ctx.Err()
		}
	}
	return finish, nil
}
