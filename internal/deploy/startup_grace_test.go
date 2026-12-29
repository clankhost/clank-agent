package deploy

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// startSequenceServer answers health checks with the given statuses in order,
// then keeps repeating the last one.
func startSequenceServer(t *testing.T, statuses ...int) (string, int, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			return
		}
		n := int(calls.Add(1)) - 1
		w.WriteHeader(statuses[min(n, len(statuses)-1)])
	}))
	t.Cleanup(srv.Close)
	host, portStr, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return host, port, &calls
}

func graceDeployer() *Deployer {
	return &Deployer{startupProbeInterval: 5 * time.Millisecond}
}

func TestStartupGraceEndsOnceTheAppIsSteadilyHealthy(t *testing.T) {
	ip, port, calls := startSequenceServer(t, 200)
	url, _ := buildHealthURL(ip, port, "/health")
	start := time.Now()
	ready, err := graceDeployer().waitStartupGrace(context.Background(), url, HealthConfig{StartupGraceSeconds: 30, TimeoutSeconds: 2})
	if err != nil || !ready {
		t.Fatalf("ready=%v err=%v", ready, err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("waited %s for a healthy app", took)
	}
	if got := calls.Load(); got != startupPasses {
		t.Fatalf("health checks = %d, want %d", got, startupPasses)
	}
}

func TestStartupGraceStartsOverAfterAFailure(t *testing.T) {
	ip, port, calls := startSequenceServer(t, 500, 200, 200, 500, 200)
	url, _ := buildHealthURL(ip, port, "/health")
	ready, err := graceDeployer().waitStartupGrace(context.Background(), url, HealthConfig{StartupGraceSeconds: 30, TimeoutSeconds: 2})
	if err != nil || !ready {
		t.Fatalf("ready=%v err=%v", ready, err)
	}
	if got := calls.Load(); got != 7 {
		t.Fatalf("health checks = %d, want 7", got)
	}
}

func TestStartupGraceUsesTheWholeTimeForAnUnhealthyApp(t *testing.T) {
	ip, port, _ := startSequenceServer(t, 500)
	url, _ := buildHealthURL(ip, port, "/health")
	start := time.Now()
	ready, err := graceDeployer().waitStartupGrace(context.Background(), url, HealthConfig{StartupGraceSeconds: 1, TimeoutSeconds: 2})
	if err != nil || ready {
		t.Fatalf("ready=%v err=%v", ready, err)
	}
	if took := time.Since(start); took < time.Second {
		t.Fatalf("gave up after %s", took)
	}
}

func TestDeployDoesNotSitOutTheGracePeriod(t *testing.T) {
	for _, replicas := range []string{"1", "2"} {
		t.Run(replicas+" replicas", func(t *testing.T) {
			ip, port, _ := startSequenceServer(t, 200)
			fake := newStrictDocker(ip, "clank-api-old")
			start := time.Now()
			statuses, err := deployAPI(context.Background(), fake, port, replicas, HealthConfig{Path: "/health", Retries: 1, StartupGraceSeconds: 60})
			if err != nil || !slices.Contains(statuses, "active") {
				t.Fatalf("err=%v statuses=%v", err, statuses)
			}
			if took := time.Since(start); took > 30*time.Second {
				t.Fatalf("deploy took %s", took)
			}
		})
	}
}

// An app that opens its port after the first probe must not wait for the whole
// grace period plus a retry interval.
func TestLateOpeningPortIsNoticedQuickly(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	host, portStr, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(portStr)
	l.Close()

	opened := make(chan *http.Server, 1)
	go func() {
		time.Sleep(4 * time.Second)
		srv := &http.Server{Addr: addr, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})}
		opened <- srv
		_ = srv.ListenAndServe()
	}()
	t.Cleanup(func() { (<-opened).Close() })

	start := time.Now()
	statuses, err := deployAPI(context.Background(), newStrictDocker(host), port, "1", HealthConfig{StartupGraceSeconds: 60})
	if err != nil || !slices.Contains(statuses, "active") {
		t.Fatalf("err=%v statuses=%v", err, statuses)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Fatalf("deploy took %s", took)
	}
}

// A deploy cancelled while a check is running must not be reported as healthy.
func TestStartupGraceStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == startupPasses {
			cancel()
		}
	}))
	defer srv.Close()
	ready, err := graceDeployer().waitStartupGrace(ctx, srv.URL, HealthConfig{StartupGraceSeconds: 30})
	if ready || err == nil {
		t.Fatalf("ready=%v err=%v, want a cancelled wait", ready, err)
	}
}

func TestStartupGraceIsNotExtendedByAHangingCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(8 * time.Second):
		}
	}))
	defer srv.Close()
	start := time.Now()
	ready, _ := graceDeployer().waitStartupGrace(context.Background(), srv.URL, HealthConfig{StartupGraceSeconds: 1, TimeoutSeconds: 20})
	if took := time.Since(start); ready || took > 4*time.Second {
		t.Fatalf("ready=%v after %s, want about 1s", ready, took)
	}
}

// An app that opens its port and then crashes must not go live.
func TestPortStaysOpenNoticesACrash(t *testing.T) {
	ip, port, _ := startSequenceServer(t, 200)
	if !graceDeployer().portStaysOpen(context.Background(), ip, port) {
		t.Fatal("a steady port was reported as closed")
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	crashed := l.Addr().(*net.TCPAddr).Port
	l.Close()
	if graceDeployer().portStaysOpen(context.Background(), "127.0.0.1", crashed) {
		t.Fatal("a port that closed again was reported as open")
	}
}
