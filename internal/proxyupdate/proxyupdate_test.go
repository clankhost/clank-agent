package proxyupdate

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/clankhost/clank-agent/internal/docker"
)

type fakeDocker struct {
	updated bool
	err     error
	stopped string // a site that is stopped after the swap
}

func (f *fakeDocker) ListManagedContainers(context.Context) ([]docker.ContainerInfo, error) {
	site := func(state, rule string) docker.ContainerInfo {
		return docker.ContainerInfo{State: state, Labels: map[string]string{
			"traefik.enable": "true", "traefik.http.routers.a.rule": rule,
		}}
	}
	good := "running"
	if f.updated && f.stopped == "good.test" {
		good = "exited"
	}
	return []docker.ContainerInfo{
		site(good, "Host(`good.test`)"),
		site("running", "Host(`Down.test`) && PathPrefix(`/x`)"),
		site("exited", "Host(`stopped.test`)"),
	}, nil
}

func (f *fakeDocker) UpdateTraefik(ctx context.Context, prepare, verify func(context.Context) error) error {
	if f.err != nil {
		return f.err
	}
	if err := prepare(ctx); err != nil {
		return err
	}
	f.updated = true
	return verify(ctx)
}

func TestUpdate(t *testing.T) {
	good := answer{http: 200, https: 200, cert: true}
	for _, tc := range []struct {
		name    string
		after   func(tries int32) answer // how good.test answers after the update
		wantErr string
	}{
		{"keeps working", func(int32) answer { return good }, ""},
		{"takes a moment", func(n int32) answer {
			if n < 3 {
				return answer{http: 404, https: 404}
			}
			return good
		}, ""},
		{"breaks", func(int32) answer { return answer{http: 502, https: 502, cert: true} }, "good.test"},
		{"loses its route", func(int32) answer { return answer{http: 404, https: 404, cert: true} }, "good.test"},
		{"loses its certificate", func(int32) answer { return answer{http: 200, https: 200} }, "good.test"},
		{"stops answering", func(int32) answer { return answer{} }, "good.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := &fakeDocker{}
			u := New(d)
			u.settle, u.retry = 150*time.Millisecond, 5*time.Millisecond
			var tries atomic.Int32
			u.probe = func(_ context.Context, host string) answer {
				switch {
				case host == nobody:
					return answer{http: 404}
				case host == "good.test" && d.updated:
					return tc.after(tries.Add(1))
				case host == "good.test":
					return good
				case host == "down.test":
					return answer{http: 502} // broken before, so not the update's fault
				}
				t.Errorf("probed %s", host)
				return answer{}
			}
			reconnected := 0
			u.Reconnect = func(context.Context) { reconnected++ }
			err := u.Update(context.Background(), "cmd-1")
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Contains(err.Error(), "down.test")) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if got := u.LastFailure(); (got.Error != "") != (tc.wantErr != "") || (got.CommandID == "cmd-1") != (tc.wantErr != "") {
				t.Errorf("LastFailure() = %+v", got)
			}
			if reconnected != 2 {
				t.Errorf("reconnected %d times", reconnected)
			}
		})
	}
}

func TestSiteStoppedDuringTheUpdateDoesNotUndoIt(t *testing.T) {
	d := &fakeDocker{stopped: "good.test"}
	u := New(d)
	u.settle, u.retry = 150*time.Millisecond, 5*time.Millisecond
	u.probe = func(_ context.Context, host string) answer {
		if host == nobody || host == "good.test" && d.updated {
			return answer{http: 404}
		}
		return answer{http: 200}
	}
	if err := u.Update(context.Background(), "cmd-1"); err != nil {
		t.Fatal(err)
	}
}

func TestSlowSitesThatAnsweredCount(t *testing.T) {
	u := New(&fakeDocker{})
	u.settle = 20 * time.Millisecond
	u.probe = func(ctx context.Context, host string) answer {
		if host == "down.test" {
			<-ctx.Done() // the last site keeps the round going until time is up
		}
		return answer{http: 200}
	}
	before := map[string]answer{"good.test": {http: 200}, "down.test": {http: 200, https: 200}}
	err := u.waitForSites(context.Background(), before)
	if err == nil || strings.Contains(err.Error(), "good.test") || !strings.Contains(err.Error(), "down.test") {
		t.Fatalf("err = %v", err)
	}
}

func TestUpdateRefusesWhatItCannotCheck(t *testing.T) {
	d := &fakeDocker{}
	u := New(d)
	u.probe = func(context.Context, string) answer { return answer{} }
	if err := u.Update(context.Background(), "cmd-1"); err == nil || d.updated {
		t.Fatalf("err = %v, updated = %v", err, d.updated)
	}
}

func TestUpToDateIsNotAnError(t *testing.T) {
	u := New(&fakeDocker{err: docker.ErrTraefikCurrent})
	u.probe = func(context.Context, string) answer { return answer{http: 404} }
	if err := u.Update(context.Background(), "cmd-1"); err != nil || u.LastFailure() != (Failure{}) {
		t.Fatalf("err = %v, last = %+v", err, u.LastFailure())
	}
	u.docker = &fakeDocker{err: errors.New("no")}
	if err := u.Update(context.Background(), "cmd-1"); err == nil || u.LastFailure().Error == "" {
		t.Fatal("a failure was not remembered")
	}
}

func TestProbeLocal(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "example.com" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "https://elsewhere.test/", http.StatusFound)
	})
	plain, secure := httptest.NewServer(handler), httptest.NewTLSServer(handler)
	defer plain.Close()
	defer secure.Close()
	probe := probeLocal(plain.Listener.Addr().String(), secure.Listener.Addr().String())
	// httptest's certificate is for example.com.
	if got, want := probe(context.Background(), "example.com"), (answer{302, 302, true}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got, want := probe(context.Background(), "other.test"), (answer{404, 404, false}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got := probeLocal("127.0.0.1:1", "127.0.0.1:1")(context.Background(), "example.com"); got != (answer{}) {
		t.Errorf("got %+v from a closed port", got)
	}
}

func TestSiteHosts(t *testing.T) {
	containers, _ := (&fakeDocker{}).ListManagedContainers(context.Background())
	if got := siteHosts(containers); !slices.Equal(got, []string{"down.test", "good.test"}) {
		t.Errorf("got %v", got)
	}
}
