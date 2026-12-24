package agent

import (
	"context"
	"log"
	"sync"
	"time"
)

// serviceOps serializes deploys, backups/restores, and removals per service
// slug: at most one deploy or backup/restore runs for a given slug at a time,
// a removal cancels any in-flight or queued operation for that slug and waits
// for the active one to stop, and operations arriving during a removal wait
// for it to finish. The zero value is ready to use.
type serviceOps struct {
	mu       sync.Mutex
	deploys  map[string]map[*deployRun]struct{}
	removals map[string]chan struct{} // closed when the removal finishes
}

type deployRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// activeRunLocked returns the currently active operation for slug, if any.
// Caller must hold o.mu.
func (o *serviceOps) activeRunLocked(slug string) *deployRun {
	for run := range o.deploys[slug] {
		return run
	}
	return nil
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

// beginOp acquires exclusive access for a deploy or backup/restore of slug.
// Only one such operation runs per slug at a time. The returned context is
// cancelled if the service is removed; finish must be called when done.
func (o *serviceOps) beginOp(ctx context.Context, slug string) (context.Context, func(), error) {
	for {
		if err := o.awaitRemoval(ctx, slug); err != nil {
			return nil, nil, err
		}
		if active := o.activeRunLocked(slug); active != nil {
			done := active.done
			o.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-done:
				// If a removal started while we were queued behind the active op,
				// cancel this queued op so it cannot resurrect a removed service.
				o.mu.Lock()
				_, removing := o.removals[slug]
				o.mu.Unlock()
				if removing {
					return nil, nil, context.Canceled
				}
				continue
			}
		}

		deployCtx, cancel := context.WithCancel(ctx)
		run := &deployRun{cancel: cancel, done: make(chan struct{})}
		if o.deploys == nil {
			o.deploys = make(map[string]map[*deployRun]struct{})
		}
		if o.deploys[slug] == nil {
			o.deploys[slug] = make(map[*deployRun]struct{})
		}
		o.deploys[slug][run] = struct{}{}
		o.mu.Unlock()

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
}

// beginDeploy registers a deploy of slug, serialized against other deploys,
// backups/restores, and removals of the same slug.
func (o *serviceOps) beginDeploy(ctx context.Context, slug string) (context.Context, func(), error) {
	return o.beginOp(ctx, slug)
}

// beginBackup registers a backup or restore of slug, serialized against deploys,
// other backups/restores, and removals of the same slug.
func (o *serviceOps) beginBackup(ctx context.Context, slug string) (context.Context, func(), error) {
	return o.beginOp(ctx, slug)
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
