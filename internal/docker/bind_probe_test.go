package docker

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/network"
)

func TestProbePortDoesNotFollowRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/unreachable", http.StatusFound)
	}))
	defer srv.Close()
	host, portStr, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(portStr)
	if got := ProbePort(context.Background(), host, port); got != "http" {
		t.Fatalf("ProbePort() = %q, want http", got)
	}
}

func TestVolumeExists(t *testing.T) {
	mgr := newTestDockerManager(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/volumes/there"):
			_, _ = w.Write([]byte(`{"Name":"there"}`))
		case strings.HasSuffix(r.URL.Path, "/volumes/gone"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no such volume"}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	if ok, err := mgr.VolumeExists(context.Background(), "there"); !ok || err != nil {
		t.Errorf("there: %v, %v", ok, err)
	}
	if ok, err := mgr.VolumeExists(context.Background(), "gone"); ok || err != nil {
		t.Errorf("gone: %v, %v", ok, err)
	}
	if _, err := mgr.VolumeExists(context.Background(), "broken"); err == nil {
		t.Error("a daemon error was reported as a missing volume")
	}
}

func mustPortBindings(t *testing.T, bindIPs []string) network.PortMap {
	t.Helper()
	ports, err := traefikPortBindings(bindIPs)
	if err != nil {
		t.Fatal(err)
	}
	return ports
}

func TestEnsureTraefikRefusesBadAddressBeforeTouchingTheOldProxy(t *testing.T) {
	mgr := newTestDockerManager(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	if err := mgr.EnsureTraefik(context.Background(), []string{"not-an-ip"}); err == nil {
		t.Fatal("an invalid bind address was accepted")
	}
}

func TestMissingBindIP(t *testing.T) {
	lanOnly := mustPortBindings(t, []string{"10.0.0.5"})
	for _, tc := range []struct {
		name     string
		bindings network.PortMap
		want     []string
		missing  string
	}{
		{"covered", lanOnly, []string{"10.0.0.5"}, ""},
		{"public address missing", lanOnly, []string{"203.0.113.7", "10.0.0.5"}, "203.0.113.7"},
		{"all interfaces", mustPortBindings(t, nil), []string{"203.0.113.7"}, ""},
		{"unknown bindings", nil, []string{"203.0.113.7"}, ""},
		{"nothing required", lanOnly, nil, ""},
	} {
		if got := (TraefikStatus{PortBindings: tc.bindings}).missingBindIP(tc.want); got != tc.missing {
			t.Errorf("%s: missingBindIP() = %q, want %q", tc.name, got, tc.missing)
		}
	}
}

func TestEnsureTraefikAddsPublicBindIP(t *testing.T) {
	for _, tc := range []struct {
		name       string
		publicBusy bool
		want       []string // host IPs of each created container
	}{
		{"address is free", false, []string{"203.0.113.7,10.0.0.5,127.0.0.1"}},
		{"address is taken", true, []string{"203.0.113.7,10.0.0.5,127.0.0.1", "10.0.0.5,127.0.0.1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var created []string
			mgr := newTestDockerManager(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				path := r.URL.Path
				switch {
				case strings.HasSuffix(path, "/containers/json"):
					_, _ = w.Write([]byte(`[{"Id":"traefik-old","Names":["/clank-traefik"],"State":"running"}]`))
				case strings.HasSuffix(path, "/containers/traefik-old/json"):
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Id":         "traefik-old",
						"State":      map[string]any{"Running": true},
						"HostConfig": map[string]any{"PortBindings": mustPortBindings(t, []string{"10.0.0.5"})},
						"Config":     map[string]any{"Cmd": []string{traefikACMEChallenge, traefikACMEStorage}},
						"Mounts":     []map[string]any{{"Destination": "/acme"}},
					})
				case strings.HasSuffix(path, "/containers/create"):
					var body struct {
						HostConfig struct{ PortBindings network.PortMap }
					}
					_ = json.NewDecoder(r.Body).Decode(&body)
					var ips []string
					for _, b := range body.HostConfig.PortBindings[httpsPort] {
						ips = append(ips, b.HostIP.String())
					}
					created = append(created, strings.Join(ips, ","))
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"Id":"traefik-new"}`))
				case strings.HasSuffix(path, "/containers/traefik-new/start") && tc.publicBusy && len(created) == 1:
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"message":"address already in use"}`))
				case strings.HasSuffix(path, "/containers/traefik-new/json"):
					_, _ = w.Write([]byte(`{"Id":"traefik-new","State":{"Running":true},"NetworkSettings":{"Networks":{},"Ports":{"80/tcp":[{"HostPort":"80"}]}}}`))
				default:
					_, _ = w.Write([]byte(`{}`))
				}
			}))
			if err := mgr.EnsureTraefik(context.Background(), []string{"203.0.113.7", "10.0.0.5"}); err != nil {
				t.Fatalf("EnsureTraefik() error = %v", err)
			}
			if !slices.Equal(created, tc.want) {
				t.Fatalf("created containers bound to %q, want %q", created, tc.want)
			}
		})
	}
}
