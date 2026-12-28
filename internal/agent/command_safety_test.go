package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	clankv1 "github.com/clankhost/clank-agent/gen/clank/v1"
	"github.com/clankhost/clank-agent/internal/grpcclient"
)

const twoProjectContainers = `[
	{"Id":"a-1","Names":["/clank-alpha-api-1"],"State":"running","Labels":{"clank.service_id":"svc-a","clank.project_network":"clank-project-alpha","clank.deployment_id":"dep-a"}},
	{"Id":"a-0","Names":["/clank-api-0"],"State":"exited","Labels":{"clank.project_network":"clank-project-alpha"}},
	{"Id":"b-1","Names":["/clank-beta-api-1"],"State":"running","Labels":{"clank.service_id":"svc-b","clank.project_network":"clank-project-beta","clank.deployment_id":"dep-b"}}
]`

// listingDocker is a removalDocker with configurable containers.
type listingDocker struct {
	removalDocker
	containers string
}

func (d *listingDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/containers/json") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(d.containers))
		return
	}
	d.removalDocker.ServeHTTP(w, r)
}

func TestRemoveNeverTouchesAnotherProjectsService(t *testing.T) {
	for _, tc := range []struct {
		name         string
		containers   string
		deploymentID string
		want         []string
		wantOK       bool
	}{
		{"ambiguous slug", twoProjectContainers, "", nil, false},
		{"identified by deployment", twoProjectContainers, "dep-a", []string{"a-1", "a-0"}, true},
		{"only one owner", strings.ReplaceAll(strings.ReplaceAll(twoProjectContainers, "svc-b", "svc-a"), "beta", "alpha"), "", []string{"a-1", "a-0", "b-1"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := &listingDocker{containers: tc.containers}
			h := &CommandHandler{docker: newMockDockerManagerForHandler(t, daemon)}
			deployCtx, finish, err := h.serviceOps.beginDeploy(context.Background(), "api")
			if err != nil {
				t.Fatal(err)
			}
			testDone := make(chan struct{})
			defer close(testDone)
			go func() {
				select {
				case <-deployCtx.Done():
				case <-testDone:
				}
				finish()
			}()

			stream := newFakeConnectStream()
			h.HandleContainerCommand(context.Background(), stream, &clankv1.ContainerCommand{
				Action: clankv1.ContainerCommand_REMOVE, ServiceSlug: "api", DeploymentId: tc.deploymentID,
			})
			res := stream.sent[0].GetCommandResult()
			if res.GetSuccess() != tc.wantOK || !slices.Equal(daemon.removals(), tc.want) {
				t.Fatalf("success=%v removed=%v output=%q, want success=%v removed=%v", res.GetSuccess(), daemon.removals(), res.GetOutput(), tc.wantOK, tc.want)
			}
			if !tc.wantOK && deployCtx.Err() != nil {
				t.Fatal("a refused removal cancelled a deploy")
			}
		})
	}
}

func TestExecBySlugRefusesToGuess(t *testing.T) {
	h := &CommandHandler{docker: newMockDockerManagerForHandler(t, &listingDocker{containers: twoProjectContainers})}
	stream := newFakeConnectStream()
	h.HandleContainerCommand(context.Background(), stream, &clankv1.ContainerCommand{
		Action: containerActionExec, ServiceSlug: "api", VolumeNames: []string{"id"},
	})
	if res := stream.sent[0].GetCommandResult(); res.GetSuccess() || !strings.Contains(res.GetOutput(), "several services") {
		t.Fatalf("result = %v", res)
	}
}

// Every mutating command must survive the stream it arrived on, and its result
// must reach the next connection.
func TestCommandsSurviveStreamRecycle(t *testing.T) {
	h := &CommandHandler{docker: newMockDockerManagerForHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Err() != nil {
			t.Errorf("%s was cancelled", r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	})), currentVersion: "1.0.0"}
	handlers := (&Agent{rootCtx: context.Background(), handler: h}).commandHandlers()

	dead, cancel := context.WithCancel(context.Background())
	cancel()
	var router streamRouter // no live connection
	stream := router.routed(&liveStream{ConnectStream: newFakeConnectStream()})

	handlers.OnContainerCommand(dead, stream, &clankv1.ContainerCommand{CommandId: "stop", Action: clankv1.ContainerCommand_STOP, ContainerName: "c"})
	handlers.OnMaintenance(dead, stream, &clankv1.MaintenanceCommand{CommandId: "maintenance", Action: 99})
	handlers.OnUpdate(dead, stream, &clankv1.UpdateCommand{Version: "1.0.0"})

	next := newFakeConnectStream()
	h.DrainPendingResults(next)
	if len(next.sent) != 3 {
		t.Fatalf("delivered %d results, want 3: %v", len(next.sent), next.sent)
	}
	if res := next.sent[0].GetCommandResult(); !res.GetSuccess() {
		t.Errorf("STOP failed after the stream recycled: %s", res.GetOutput())
	}
	if !next.sent[2].GetUpdateResult().GetSuccess() {
		t.Error("update result was not delivered")
	}
}

func TestQueuedDeployThatTimesOutReportsFailure(t *testing.T) {
	h := &CommandHandler{buildSem: make(chan struct{}, 1)}
	h.buildSem <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	stream := newFakeConnectStream()
	h.HandleDeploy(ctx, stream, &clankv1.DeployCommand{DeploymentId: "d1", ServiceSlug: "api"})
	if got := stream.statuses(); !slices.Equal(got, []string{"failed"}) {
		t.Fatalf("statuses = %v, want [failed]", got)
	}
}

func TestDeployCommandHasNoDeadlineWhileQueued(t *testing.T) {
	h := &CommandHandler{buildSem: make(chan struct{}, 1)}
	h.buildSem <- struct{}{}
	root, stop := context.WithCancel(context.Background())
	handlers := (&Agent{rootCtx: root, handler: h}).commandHandlers()
	stream := newFakeConnectStream()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handlers.OnDeploy(context.Background(), stream, &clankv1.DeployCommand{DeploymentId: "d1", ServiceSlug: "api"})
	}()
	stop() // shutting down is not a deploy failure
	<-done
	if len(stream.sent) != 0 {
		t.Fatalf("sent %v on shutdown", stream.sent)
	}
}

func TestUnknownDiskSpaceDoesNotBlockDeploy(t *testing.T) {
	daemon := newMockDockerManagerForHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"DockerRootDir":"/no/such/dir/inside/a/vm"}`))
	}))
	h := &CommandHandler{docker: daemon, cfg: &Config{}, buildSem: make(chan struct{}, 1)}
	stream := newFakeConnectStream()
	// No image and no repository: the deploy fails right after the disk check.
	h.HandleDeploy(context.Background(), stream, &clankv1.DeployCommand{DeploymentId: "d1", ServiceSlug: "api"})
	if msg := stream.sent[0].GetDeployProgress().GetMessage(); !strings.Contains(msg, "No image to deploy") {
		t.Fatalf("message = %q, want the deploy to get past the disk check", msg)
	}
}

func TestWorkTracker(t *testing.T) {
	var w workTracker
	done, ok := w.begin()
	if !ok {
		t.Fatal("begin() refused work")
	}
	w.close()
	if _, ok := w.begin(); ok {
		t.Fatal("begin() accepted work after close()")
	}
	if w.wait(time.Millisecond, nil) {
		t.Fatal("wait() did not see the running work")
	}
	var finished atomic.Bool
	go func() {
		time.Sleep(10 * time.Millisecond)
		finished.Store(true)
		done()
	}()
	if !w.wait(5*time.Second, nil) || !finished.Load() {
		t.Fatal("wait() returned before the work finished")
	}
}

func TestCommandsAreRefusedWhileRestarting(t *testing.T) {
	h := &CommandHandler{}
	h.work.close()
	stream, ctx := newFakeConnectStream(), context.Background()
	h.HandleDeploy(ctx, stream, &clankv1.DeployCommand{DeploymentId: "d1"})
	h.HandleContainerCommand(ctx, stream, &clankv1.ContainerCommand{Action: clankv1.ContainerCommand_REMOVE})
	h.HandleMaintenance(ctx, stream, &clankv1.MaintenanceCommand{})
	h.HandleBackup(ctx, stream, &clankv1.BackupCommand{BackupId: "b1"})
	h.HandlePushImage(ctx, stream, &clankv1.PushImageCommand{})
	h.HandleEndpoint(ctx, stream, &clankv1.EndpointCommand{EndpointId: "e1"})
	if len(stream.sent) != 6 {
		t.Fatalf("sent %d results, want one per command", len(stream.sent))
	}
	for i, msg := range stream.sent {
		if !strings.Contains(fmt.Sprint(msg), errRestarting.Error()) {
			t.Errorf("result %d = %v, want %v", i, msg, errRestarting)
		}
	}
}

// A saved refusal would be sent after the restart, when the server has already
// been given the deploy again.
func TestDeployRefusalIsNotSavedForLater(t *testing.T) {
	h := &CommandHandler{}
	h.work.close()
	h.HandleDeploy(context.Background(), brokenStream{}, &clankv1.DeployCommand{DeploymentId: "d1"})
	if n := h.PendingResultCount(); n != 0 {
		t.Fatalf("saved %d results, want none", n)
	}
}

type brokenStream struct{ grpcclient.ConnectStream }

func (brokenStream) Send(*clankv1.AgentMessage) error { return errors.New("stream closed") }

func TestUpdateRestartsOnlyAfterRunningWork(t *testing.T) {
	restarted := make(chan struct{})
	h := &CommandHandler{restart: func() { close(restarted) }}
	done, _ := h.work.begin()
	stream := newFakeConnectStream()
	go h.finishUpdate(context.Background(), stream, "2.0.0")

	select {
	case <-restarted:
		t.Fatal("restarted while a command was running")
	case <-time.After(700 * time.Millisecond): // longer than the ACK flush delay
	}
	done()
	select {
	case <-restarted:
	case <-time.After(5 * time.Second):
		t.Fatal("did not restart after the command finished")
	}
	if len(stream.sent) != 1 || !stream.sent[0].GetUpdateResult().GetSuccess() {
		t.Fatalf("sent %v, want one successful update result", stream.sent)
	}
}
