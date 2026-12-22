package selfupdate

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"time"
)

// maxStartupAttempts is how many times an unconfirmed new binary may start
// before it is considered to be crash-looping and is rolled back.
const maxStartupAttempts = 3

// ErrRolledBack means the previous binary was restored and this process must
// exit so the service manager starts it.
var ErrRolledBack = errors.New("self-update rolled back, restart required")

// Guard tracks a self-update that has not been confirmed yet. Exactly one of
// Confirm or a rollback by Watch takes effect.
type Guard struct {
	mu        sync.Mutex
	dir       string
	state     *UpdateState
	settled   bool
	confirmed chan struct{}
}

// BeginStartup counts this start against a pending self-update. Call it before
// anything that can fail, so that a binary crashing during startup uses up its
// attempts. It returns nil when no update is pending, and ErrRolledBack once the
// attempts are exhausted and the previous binary has been restored.
func BeginStartup(currentVersion string) (*Guard, error) {
	// State and backups live next to the binary (always writable under
	// systemd sandbox), not in the config dir which may be read-only.
	dir := BinDir()
	state := LoadState(dir)
	if state == nil || state.Status != "pending" {
		return nil, nil
	}
	if strings.TrimPrefix(state.FromVersion, "v") == strings.TrimPrefix(currentVersion, "v") {
		// The update never replaced the binary, or was already rolled back.
		log.Printf("[update] Still running %s, discarding pending update to %s", currentVersion, state.ToVersion)
		ClearState(dir)
		return nil, nil
	}

	g := &Guard{dir: dir, state: state, confirmed: make(chan struct{})}
	state.Attempts++
	if state.Attempts > maxStartupAttempts {
		log.Printf("[update] Version %s was not confirmed after %d starts", currentVersion, maxStartupAttempts)
		if g.rollback() {
			return nil, ErrRolledBack
		}
		return g, nil // nothing to go back to: keep trying with this binary
	}

	log.Printf("[update] Update from %s to %s awaiting confirmation (start %d/%d)",
		state.FromVersion, state.ToVersion, state.Attempts, maxStartupAttempts)
	if err := SaveState(dir, state); err != nil {
		log.Printf("[update] Failed to record startup attempt: %v", err)
	}
	return g, nil
}

// Confirm marks the update as good and deletes the previous binary.
func (g *Guard) Confirm() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.settled {
		return
	}
	g.settled = true
	log.Printf("[update] Control-plane connection healthy, update from %s to %s confirmed", g.state.FromVersion, g.state.ToVersion)
	ClearState(g.dir)
	CleanupBackup()
	close(g.confirmed)
}

// Watch rolls back and calls exit if the update is not confirmed within grace.
// It returns early once the update is confirmed or ctx is cancelled.
func (g *Guard) Watch(ctx context.Context, grace time.Duration, exit func()) {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-g.confirmed:
		return
	case <-timer.C:
	}
	log.Printf("[update] No healthy control-plane connection within %s of updating to %s", grace, g.state.ToVersion)
	if g.rollback() {
		exit()
	}
}

// rollback restores the previous binary. It reports false, leaving the pending
// state in place, if the update was already settled or the restore failed.
func (g *Guard) rollback() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.settled {
		return false
	}
	if err := Rollback(); err != nil {
		log.Printf("[update] Rollback failed, staying on %s: %v", g.state.ToVersion, err)
		return false
	}
	g.settled = true
	ClearState(g.dir)
	log.Printf("[update] Exiting for restart with previous binary %s", g.state.FromVersion)
	return true
}
