package agent

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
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
