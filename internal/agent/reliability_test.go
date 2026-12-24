package agent

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clankv1 "github.com/clankhost/clank-agent/gen/clank/v1"
	"github.com/clankhost/clank-agent/internal/selfupdate"
	"google.golang.org/protobuf/proto"
)

func TestTruncateUTF8AlwaysMarshals(t *testing.T) {
	for _, char := range []string{"x", "é", "✓", "🚀", "\xffa"} {
		for offset := 0; offset < 4; offset++ {
			got := truncateUTF8(strings.Repeat("a", offset)+strings.Repeat(char, maxStartupLogBytes), maxStartupLogBytes)
			if len(got) > maxStartupLogBytes || len(got) < maxStartupLogBytes-3 { // at most one character short
				t.Errorf("%q offset %d: length %d", char, offset, len(got))
			}
			if _, err := proto.Marshal(&clankv1.DeployProgress{StartupLogs: got}); err != nil {
				t.Errorf("%q offset %d: %v", char, offset, err)
			}
		}
	}
	if got := truncateUTF8("short ✓", maxStartupLogBytes); got != "short ✓" {
		t.Errorf("short logs changed to %q", got)
	}
}

// marshalingStream fails like grpc-go: a marshal error also ends the stream.
type marshalingStream struct {
	*fakeConnectStream
	dead bool
}

func (s *marshalingStream) Send(m *clankv1.AgentMessage) error {
	if s.dead {
		return errors.New("EOF")
	}
	if _, err := proto.Marshal(m); err != nil {
		s.dead = true
		return err
	}
	return s.fakeConnectStream.Send(m)
}

func TestPoisonDeployResultIsDeliveredWithoutLogs(t *testing.T) {
	h := &CommandHandler{}
	poison := progress("failed")
	poison.GetDeployProgress().StartupLogs = "\xe2\x9c"
	h.queuePendingResult(poison)
	h.queuePendingResult(progress("active"))

	h.DrainPendingResults(&marshalingStream{fakeConnectStream: newFakeConnectStream()})
	next := &marshalingStream{fakeConnectStream: newFakeConnectStream()}
	h.DrainPendingResults(next)
	if got := next.statuses(); !slices.Equal(got, []string{"failed", "active"}) {
		t.Fatalf("delivered %v, want [failed active]", got)
	}
}

// removalDocker fakes a daemon holding one container of service "api".
type removalDocker struct {
	mu         sync.Mutex
	removed    []string
	volumeCode int
}

func (d *removalDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodDelete:
		d.removed = append(d.removed, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
		if strings.Contains(r.URL.Path, "/volumes/") && d.volumeCode != 0 {
			w.WriteHeader(d.volumeCode)
			_, _ = w.Write([]byte(`{"message":"simulated"}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(r.URL.Path, "/containers/json"):
		_, _ = w.Write([]byte(`[{"Id":"api-container","Names":["/clank-api"],"State":"running"}]`))
	case strings.HasSuffix(r.URL.Path, "/json"):
		_, _ = w.Write([]byte(`[]`))
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (d *removalDocker) removals() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.removed)
}

func sendRemove(h *CommandHandler) *clankv1.CommandResult {
	stream := newFakeConnectStream()
	h.HandleContainerCommand(context.Background(), stream, &clankv1.ContainerCommand{
		CommandId: "rm", Action: clankv1.ContainerCommand_REMOVE, ServiceSlug: "api", VolumeNames: []string{"api-data"},
	})
	return stream.sent[0].GetCommandResult()
}

func TestRemoveCancelsInFlightDeployAndRemovesService(t *testing.T) {
	daemon := &removalDocker{}
	h := &CommandHandler{docker: newMockDockerManagerForHandler(t, daemon)}

	deployCtx, finishDeploy, err := h.serviceOps.beginDeploy(context.Background(), "api")
	if err != nil {
		t.Fatal(err)
	}
	otherCtx, finishOther, _ := h.serviceOps.beginDeploy(context.Background(), "web")
	defer finishOther()

	result := make(chan *clankv1.CommandResult, 1)
	go func() { result <- sendRemove(h) }()

	select {
	case <-deployCtx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("REMOVE did not cancel the in-flight deploy")
	}
	if got := daemon.removals(); len(got) != 0 {
		t.Fatalf("removed %v while the deploy could still start containers", got)
	}

	// A new deploy of the same slug must not be swept up by this removal.
	waitCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, _, err := h.serviceOps.beginDeploy(waitCtx, "api"); err == nil {
		t.Fatal("a new deploy started during the removal")
	}

	finishDeploy()
	if res := <-result; !res.GetSuccess() {
		t.Fatalf("REMOVE failed: %s", res.GetOutput())
	}
	if got := daemon.removals(); !slices.Equal(got, []string{"api-container", "api-data"}) {
		t.Fatalf("removed %v, want the container and its volume", got)
	}
	if otherCtx.Err() != nil {
		t.Fatal("another service's deploy was cancelled")
	}
	_, finish, err := h.serviceOps.beginDeploy(context.Background(), "api")
	if err != nil {
		t.Fatalf("deploy after removal: %v", err)
	}
	finish()
}

func TestRemoveCancelsDeployQueuedForBuildSlot(t *testing.T) {
	h := &CommandHandler{docker: newMockDockerManagerForHandler(t, &removalDocker{}), buildSem: make(chan struct{}, 1)}
	h.buildSem <- struct{}{} // another build holds the only slot

	stream := newFakeConnectStream()
	done := make(chan struct{})
	go func() {
		h.HandleDeploy(context.Background(), stream, &clankv1.DeployCommand{DeploymentId: "d1", ServiceSlug: "api"})
		close(done)
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		h.serviceOps.mu.Lock()
		queued := len(h.serviceOps.deploys["api"]) == 1
		h.serviceOps.mu.Unlock()
		if queued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("deploy was never registered")
		}
	}

	if res := sendRemove(h); !res.GetSuccess() {
		t.Fatalf("REMOVE failed: %s", res.GetOutput())
	}
	<-done
	if len(stream.sent) != 0 {
		t.Fatalf("queued deploy ran after the service was removed: %v", stream.sent)
	}
}

func TestRemoveProceedsWhenDeployWillNotStop(t *testing.T) {
	var ops serviceOps
	_, finishDeploy, _ := ops.beginDeploy(context.Background(), "api")
	defer finishDeploy()
	finish, err := ops.beginRemoval(context.Background(), "api", time.Millisecond)
	if err != nil {
		t.Fatalf("beginRemoval() error = %v", err)
	}
	finish()
}

func TestRemoveReportsVolumeOutcome(t *testing.T) {
	for code, want := range map[int]bool{
		http.StatusNoContent: true,
		http.StatusNotFound:  true, // already gone
		http.StatusConflict:  false,
	} {
		h := &CommandHandler{docker: newMockDockerManagerForHandler(t, &removalDocker{volumeCode: code})}
		if res := sendRemove(h); res.GetSuccess() != want {
			t.Errorf("volume status %d: success=%v output=%q, want %v", code, res.GetSuccess(), res.GetOutput(), want)
		}
	}
}

func TestUpdateIsConfirmedOnlyByAStreamThatStaysOpen(t *testing.T) {
	orig := updateHealthyAfter
	updateHealthyAfter = 50 * time.Millisecond
	t.Cleanup(func() { updateHealthyAfter = orig })

	dir := selfupdate.BinDir() // next to the test binary, in go's temp dir
	if err := selfupdate.SaveState(dir, &selfupdate.UpdateState{Status: "pending", FromVersion: "1.0.0", ToVersion: "2.0.0"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { selfupdate.ClearState(dir) })
	guard, err := selfupdate.BeginStartup("2.0.0")
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{}
	a.SetUpdateGuard(guard)

	rejected, cancel := context.WithCancel(context.Background())
	cancel() // the server refused the agent, which ends the stream
	a.confirmUpdateWhenHealthy(rejected)
	if selfupdate.LoadState(dir) == nil {
		t.Fatal("a rejected connection confirmed the update")
	}
	a.confirmUpdateWhenHealthy(context.Background())
	if selfupdate.LoadState(dir) != nil {
		t.Fatal("a healthy connection did not confirm the update")
	}
}

func TestConcurrentDeploysAreSerializedPerService(t *testing.T) {
	var ops serviceOps

	_, finish1, err := ops.beginDeploy(context.Background(), "api")
	if err != nil {
		t.Fatal(err)
	}

	// Different service deploys concurrently without waiting.
	_, finishOther, err := ops.beginDeploy(context.Background(), "web")
	if err != nil {
		t.Fatal(err)
	}
	finishOther()

	// Second deploy for the same slug must block until finish1() is called.
	acquired := make(chan func(), 1)
	go func() {
		_, finish2, err := ops.beginDeploy(context.Background(), "api")
		if err != nil {
			t.Errorf("second beginDeploy failed: %v", err)
			return
		}
		acquired <- finish2
	}()

	select {
	case <-acquired:
		t.Fatal("second deploy for same service ran concurrently with first")
	case <-time.After(30 * time.Millisecond):
	}

	finish1()
	select {
	case finish2 := <-acquired:
		finish2()
	case <-time.After(2 * time.Second):
		t.Fatal("second deploy did not proceed after first finished")
	}
}

func TestRemoveCancelsQueuedDeployBehindActiveDeploy(t *testing.T) {
	var ops serviceOps

	ctx1, finish1, err := ops.beginDeploy(context.Background(), "api")
	if err != nil {
		t.Fatal(err)
	}

	queuedErr := make(chan error, 1)
	go func() {
		_, finish2, err := ops.beginDeploy(context.Background(), "api")
		if err == nil {
			finish2()
		}
		queuedErr <- err
	}()
	time.Sleep(20 * time.Millisecond)

	remDone := make(chan func(), 1)
	go func() {
		finishRem, err := ops.beginRemoval(context.Background(), "api", 2*time.Second)
		if err != nil {
			t.Errorf("beginRemoval failed: %v", err)
			return
		}
		remDone <- finishRem
	}()

	select {
	case <-ctx1.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("REMOVE did not cancel active deploy")
	}
	finish1()

	select {
	case err := <-queuedErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("queued deploy err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued deploy did not exit after REMOVE")
	}

	select {
	case finishRem := <-remDone:
		finishRem()
	case <-time.After(2 * time.Second):
		t.Fatal("REMOVE did not proceed")
	}
}

func TestBackupAndDeployAreSerializedAndRemoveCancelsBackup(t *testing.T) {
	var ops serviceOps

	backupCtx, finishBackup, err := ops.beginBackup(context.Background(), "db")
	if err != nil {
		t.Fatal(err)
	}

	// Deploy must wait while backup/restore holds the service lock.
	deployStarted := make(chan struct{})
	go func() {
		_, finishDeploy, err := ops.beginDeploy(context.Background(), "db")
		if err == nil {
			close(deployStarted)
			finishDeploy()
		}
	}()

	select {
	case <-deployStarted:
		t.Fatal("deploy started while backup/restore was active")
	case <-time.After(30 * time.Millisecond):
	}

	// REMOVE cancels the in-flight backup/restore and waits for it to finish.
	remDone := make(chan func(), 1)
	go func() {
		finishRem, err := ops.beginRemoval(context.Background(), "db", 2*time.Second)
		if err == nil {
			remDone <- finishRem
		}
	}()

	select {
	case <-backupCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("REMOVE did not cancel active backup/restore")
	}
	finishBackup()

	select {
	case finishRem := <-remDone:
		finishRem()
	case <-time.After(2 * time.Second):
		t.Fatal("REMOVE did not complete after backup finished")
	}
}

type failingOnceStream struct {
	*fakeConnectStream
	mu        sync.Mutex
	failAfter int
	onFail    func()
	sentCount int
}

func (s *failingOnceStream) Send(m *clankv1.AgentMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sentCount >= s.failAfter {
		if s.onFail != nil {
			fn := s.onFail
			s.onFail = nil
			fn()
		}
		return errors.New("stream broken")
	}
	s.sentCount++
	return s.fakeConnectStream.Send(m)
}

func TestPendingResultsPersistAndPreserveOrderOnRetry(t *testing.T) {
	spoolPath := filepath.Join(t.TempDir(), "pending-results.json")
	h := &CommandHandler{pendingSpoolPath: spoolPath}
	h.queuePendingResult(progress("built"))
	h.queuePendingResult(progress("active"))

	// Reload in a fresh handler to verify persistence across restarts.
	reloaded := &CommandHandler{pendingSpoolPath: spoolPath}
	reloaded.loadPendingResults()
	if reloaded.PendingResultCount() != 2 {
		t.Fatalf("reloaded pending count = %d, want 2", reloaded.PendingResultCount())
	}

	// Fail on the 2nd item while a 3rd item is queued concurrently; verify
	// the unsent 2nd item is prepended AHEAD of the newly queued 3rd item.
	flaky := &failingOnceStream{
		fakeConnectStream: newFakeConnectStream(),
		failAfter:         1,
		onFail: func() {
			reloaded.queuePendingResult(progress("failed"))
		},
	}
	reloaded.DrainPendingResults(flaky)

	next := newFakeConnectStream()
	reloaded.DrainPendingResults(next)
	if got := next.statuses(); !slices.Equal(got, []string{"active", "failed"}) {
		t.Fatalf("retry order = %v, want [active failed]", got)
	}
	if reloaded.PendingResultCount() != 0 {
		t.Fatalf("pending count after full drain = %d, want 0", reloaded.PendingResultCount())
	}
}

func TestFinishUpdateDrainsPendingResultsBeforeRestart(t *testing.T) {
	origTimeout := updatePendingDrainTimeout
	origPoll := updatePendingDrainPoll
	origDelay := updateAckFlushDelay
	updatePendingDrainTimeout = 500 * time.Millisecond
	updatePendingDrainPoll = 10 * time.Millisecond
	updateAckFlushDelay = 0
	t.Cleanup(func() {
		updatePendingDrainTimeout = origTimeout
		updatePendingDrainPoll = origPoll
		updateAckFlushDelay = origDelay
	})

	restarted := false
	h := &CommandHandler{
		currentVersion: "1.0.0",
		restart:        func() { restarted = true },
	}
	h.queuePendingResult(progress("active"))

	// Stream fails first send (the update ACK), then succeeds on retry.
	var attempts atomic.Int32
	stream := newFakeConnectStream()
	flaky := &recoveringStream{
		fakeConnectStream: stream,
		failUntil:         1,
		attempts:          &attempts,
	}

	h.finishUpdate(context.Background(), flaky, "2.0.0")
	if !restarted {
		t.Fatal("finishUpdate did not call restart")
	}
	if h.PendingResultCount() != 0 {
		t.Fatalf("pending results left undrained before restart: %d", h.PendingResultCount())
	}
}

type recoveringStream struct {
	*fakeConnectStream
	failUntil int32
	attempts  *atomic.Int32
}

func (s *recoveringStream) Send(m *clankv1.AgentMessage) error {
	if s.attempts.Add(1) <= s.failUntil {
		return errors.New("stream reconnecting")
	}
	return s.fakeConnectStream.Send(m)
}

func TestClaimDeploymentAtomicAndPrunesExpired(t *testing.T) {
	h := &CommandHandler{
		deploymentsSeen: map[string]time.Time{
			"expired-1": time.Now().Add(-time.Minute),
			"expired-2": time.Now().Add(-time.Second),
		},
	}

	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if h.claimDeployment("dep-race") {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()

	if winners.Load() != 1 {
		t.Fatalf("claimDeployment winners = %d, want 1", winners.Load())
	}
	h.deploymentsMu.Lock()
	_, hasExpired1 := h.deploymentsSeen["expired-1"]
	_, hasExpired2 := h.deploymentsSeen["expired-2"]
	h.deploymentsMu.Unlock()
	if hasExpired1 || hasExpired2 {
		t.Fatal("expired deployment entries were not pruned on claim")
	}
}
