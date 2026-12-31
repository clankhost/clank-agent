package certwatch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/clankhost/clank-agent/internal/docker"
)

type fakeDocker struct {
	containers []docker.ContainerInfo
	nudges     int
	ended      int
	endErr     error
	err        error
}

func (f *fakeDocker) ListManagedContainers(context.Context) ([]docker.ContainerInfo, error) {
	return f.containers, nil
}
func (f *fakeDocker) NudgeTraefik(context.Context) error    { f.nudges++; return f.err }
func (f *fakeDocker) EndTraefikNudge(context.Context) error { f.ended++; return f.endErr }

func app(state, host string) docker.ContainerInfo {
	return docker.ContainerInfo{State: state, Labels: map[string]string{
		"traefik.enable": "true",
		"traefik.http.routers.app-ep0-secure.rule":             "Host(`" + host + "`)",
		"traefik.http.routers.app-ep0-secure.tls.certresolver": "letsencrypt",
		"traefik.http.routers.app-ep0-http.rule":               "Host(`" + host + "`)",
		"traefik.http.routers.app-https-redir.rule":            "Host(`app.localhost`)",
		"traefik.http.routers.app-https-redir.tls":             "true",
	}}
}

type world struct {
	*Watcher
	docker *fakeDocker
	clock  time.Time
	addrs  []string
	cert   bool
	up     bool
}

func newWorld() *world {
	d := &fakeDocker{containers: []docker.ContainerInfo{app("running", "a.example.com")}}
	w := &world{Watcher: New(d), docker: d, clock: time.Unix(0, 0), addrs: []string{"1.2.3.4"}, up: true}
	w.now = func() time.Time { return w.clock }
	w.lookup = func(context.Context, string) ([]string, error) {
		if w.addrs == nil {
			return nil, errors.New("no such host")
		}
		return slices.Clone(w.addrs), nil
	}
	w.hasCert = func(context.Context, string) (bool, bool) { return w.cert, w.up }
	return w
}

// run checks at the usual interval for d and returns how many nudges that caused.
func (w *world) run(d time.Duration) int {
	before := w.docker.nudges
	for end := w.clock.Add(d); w.clock.Before(end); w.clock = w.clock.Add(checkInterval) {
		w.check(context.Background())
	}
	return w.docker.nudges - before
}

func TestCertHosts(t *testing.T) {
	disabled := app("running", "disabled.example.com")
	disabled.Labels["traefik.enable"] = "false"
	neutralized := app("running", "http-only.example.com")
	neutralized.Labels["traefik.http.routers.app-ep0-secure.tls.certresolver"] = ""
	got := certHosts([]docker.ContainerInfo{
		app("running", "B.example.com"), app("running", "a.example.com"),
		app("running", "a.example.com"), app("exited", "gone.example.com"),
		disabled, neutralized, {State: "running"},
	})
	if want := []string{"a.example.com", "b.example.com"}; !slices.Equal(got, want) {
		t.Fatalf("certHosts = %v, want %v", got, want)
	}
}

func TestRetriesMissingCertificateAndSlowsDown(t *testing.T) {
	w := newWorld()
	if n := w.run(retryDelays[0]); n != 0 {
		t.Fatalf("retried %d times before Traefik's own request could finish", n)
	}
	if n := w.run(10 * time.Second); n != 1 {
		t.Fatalf("nudges after the first wait = %d, want 1", n)
	}
	if n := w.run(time.Hour); n < 2 || n > 4 {
		t.Fatalf("nudges in the next hour = %d, want 2 to 4 (Let's Encrypt allows 5 failures)", n)
	}
	if n := w.run(24 * time.Hour); n > 6 {
		t.Fatalf("nudges in the next day = %d, want few", n)
	}
	w.cert = true
	if n := w.run(24 * time.Hour); n != 0 {
		t.Fatalf("nudged %d times with a good certificate", n)
	}
}

func TestDNSChangeStartsOver(t *testing.T) {
	w := newWorld()
	w.addrs = nil
	if n := w.run(24 * time.Hour); n != 0 {
		t.Fatalf("nudged %d times without DNS", n)
	}
	w.addrs = []string{"1.2.3.4"}
	if n := w.run(40 * time.Second); n != 1 {
		t.Fatalf("nudges after DNS appeared = %d, want 1", n)
	}
	w.run(24 * time.Hour)
	w.addrs = []string{"5.6.7.8"}
	if n := w.run(lookupInterval + 30*time.Second); n < 1 || n > 2 {
		t.Fatalf("nudges after DNS changed = %d, want 1 or 2", n)
	}
}

func TestRotatingOrFlakyDNSDoesNotKeepRetrying(t *testing.T) {
	w := newWorld()
	i := 0
	w.lookup = func(context.Context, string) ([]string, error) {
		i++
		if i%3 == 0 {
			return nil, errors.New("timeout")
		}
		return []string{[]string{"1.1.1.1", "2.2.2.2"}[i%2]}, nil
	}
	if n := w.run(24 * time.Hour); n > 9 {
		t.Fatalf("nudges in a day = %d, want at most 9", n)
	}
}

// One nudge retries every missing certificate, so many broken hosts added one
// after the other must not add up to more than Let's Encrypt allows.
func TestManyBrokenHostsStayWithinLimits(t *testing.T) {
	w := newWorld()
	for i := range 40 {
		w.docker.containers = append(w.docker.containers, app("running", fmt.Sprintf("h%d.example.com", i)))
		w.run(time.Minute)
	}
	type sent struct {
		at time.Time
		n  int
	}
	var all []sent
	for range int(24 * time.Hour / checkInterval) {
		if w.run(checkInterval) > 0 {
			all = append(all, sent{w.clock, len(w.hosts)})
		}
	}
	for i, first := range all {
		total := 0
		for _, s := range all[i:] {
			if s.at.Sub(first.at) < 3*time.Hour {
				total += s.n
			}
		}
		if total > 150 {
			t.Fatalf("%d requests in three hours, Let's Encrypt allows 300", total)
		}
	}
	if len(all) == 0 {
		t.Fatal("stopped retrying altogether")
	}
}

func TestFailedNudgeDoesNotUseUpARetry(t *testing.T) {
	w := newWorld()
	w.docker.err = errors.New("docker is busy")
	w.run(10 * time.Minute)
	if st := w.hosts["a.example.com"]; st.retries != 0 || w.docker.nudges < 5 {
		t.Fatalf("retries = %d after %d failed nudges, want 0 after several", st.retries, w.docker.nudges)
	}
}

func TestDoesNothingWhileTraefikIsDown(t *testing.T) {
	w := newWorld()
	w.up = false
	if n := w.run(time.Hour); n != 0 {
		t.Fatalf("nudged %d times with Traefik down", n)
	}
}

func TestRetryForOneHostDoesNotDelayANewOne(t *testing.T) {
	w := newWorld()
	w.run(retryDelays[0]) // the first host is due on the next check
	w.docker.containers = append(w.docker.containers, app("running", "new.example.com"))
	if n := w.run(checkInterval); n != 1 {
		t.Fatalf("nudges = %d, want 1 for the first host", n)
	}
	if n := w.run(retryDelays[0]); n != 1 {
		t.Fatalf("nudges = %d, want 1 for the new host after its own first wait", n)
	}
}

func TestCleansUpOnceNothingIsMissing(t *testing.T) {
	w := newWorld()
	w.run(time.Minute)
	if w.docker.nudges == 0 || w.docker.ended != 0 {
		t.Fatalf("nudges = %d, ended = %d while a certificate is missing", w.docker.nudges, w.docker.ended)
	}
	w.cert = true
	w.run(time.Hour)
	if w.docker.ended != 1 {
		t.Fatalf("ended = %d after the certificate arrived, want 1", w.docker.ended)
	}
}

func TestCleansUpAfterAnEarlierAgentAndTriesAgain(t *testing.T) {
	w := newWorld()
	w.docker.containers = nil
	w.docker.endErr = errors.New("docker is busy")
	w.run(3 * checkInterval)
	if w.docker.ended != 3 {
		t.Fatalf("ended = %d while cleaning up fails, want 3", w.docker.ended)
	}
	w.docker.endErr = nil
	w.run(time.Hour)
	if w.docker.ended != 4 {
		t.Fatalf("ended = %d, want one more", w.docker.ended)
	}
}

func TestForgetsRemovedHosts(t *testing.T) {
	w := newWorld()
	w.run(time.Minute)
	w.docker.containers = nil
	w.run(checkInterval)
	if len(w.hosts) != 0 {
		t.Fatalf("still tracking %v", w.hosts)
	}
}

func TestCertCovers(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler()) // certificate for example.com
	defer srv.Close()
	addr := srv.Listener.Addr().String()
	for host, want := range map[string]bool{"example.com": true, "other.test": false} {
		if ok, known := certCovers(context.Background(), addr, host); ok != want || !known {
			t.Errorf("certCovers(%s) = %v, %v, want %v, true", host, ok, known, want)
		}
	}
	srv.Close()
	if ok, known := certCovers(context.Background(), addr, "example.com"); ok || known {
		t.Errorf("certCovers with nothing listening = %v, %v, want false, false", ok, known)
	}
}
