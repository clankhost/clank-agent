package agent

import (
	"errors"
	"sync"
	"time"
)

// errRestarting is reported for commands that arrive after a self-update was
// installed, while the agent waits to restart. The control plane recognises the
// text (_AGENT_RESTARTING_MESSAGE in control_service.py) and sends refused
// deploys again after the restart, so keep the two in step.
var errRestarting = errors.New("the agent is restarting to apply an update, try again shortly")

// workTracker counts commands that must not be interrupted by a restart. The
// zero value is ready to use.
type workTracker struct {
	mu      sync.Mutex
	active  int
	closed  bool
	waiters []chan struct{} // closed when active drops to zero
}

// begin registers a unit of work. It reports false once the tracker is closed;
// otherwise done must be called when the work has finished.
func (t *workTracker) begin() (done func(), ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, false
	}
	t.active++
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.active--
		if t.active == 0 {
			for _, w := range t.waiters {
				close(w)
			}
			t.waiters = nil
		}
	}, true
}

// close makes begin refuse new work.
func (t *workTracker) close() {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
}

// wait blocks until no work is active, up to timeout or until stop is closed.
// It reports whether everything finished.
func (t *workTracker) wait(timeout time.Duration, stop <-chan struct{}) bool {
	t.mu.Lock()
	if t.active == 0 {
		t.mu.Unlock()
		return true
	}
	idle := make(chan struct{})
	t.waiters = append(t.waiters, idle)
	t.mu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-idle:
		return true
	case <-timer.C:
	case <-stop:
	}
	return false
}
