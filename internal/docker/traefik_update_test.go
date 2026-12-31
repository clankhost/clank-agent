package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

type proxyContainer struct {
	name, version string
	running       bool
	cmd           []string
	env           []string
	acme          string // the volume with its certificates
}

// proxyDaemon fakes a Docker daemon that remembers its containers by ID.
type proxyDaemon struct {
	mu         sync.Mutex
	containers map[string]*proxyContainer
	calls      []string
	fail       string // "<action> <id>" to refuse
	failTimes  int    // how often to refuse it, 0 for always
	restored   string // what was copied back into a container
}

func newProxyDaemon(version string) *proxyDaemon {
	config, _, _ := traefikContainerConfig(nil)
	return &proxyDaemon{containers: map[string]*proxyContainer{
		"old": {name: traefikContainerName, version: version, running: true, cmd: config.Cmd, env: append(config.Env, "PATH=/bin", "FROM_IMAGE=1"), acme: traefikACMEVolume},
	}}
}

func (d *proxyDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, path, _ := strings.Cut(r.URL.Path, "/containers/")
	id, action, _ := strings.Cut(path, "/")
	c := d.containers[id]
	call := func(name string) bool {
		d.calls = append(d.calls, name+" "+id)
		if d.fail == name+" "+id {
			if d.failTimes--; d.failTimes == 0 {
				d.fail = ""
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"simulated failure"}`))
			return false
		}
		return true
	}
	switch {
	case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
		_, _ = w.Write([]byte(`{"Id":"sha256:image","Config":{"Env":["PATH=/bin","FROM_IMAGE=1"]}}`))
	case path == "json":
		var list []map[string]any
		for id, c := range d.containers {
			if f := r.URL.Query().Get("filters"); f == "" || strings.Contains(f, "^/"+c.name+"$") {
				list = append(list, map[string]any{"Id": id, "Names": []string{"/" + c.name}, "State": "running"})
			}
		}
		_ = json.NewEncoder(w).Encode(list)
	case path == "create":
		id = "new"
		if !call("create") {
			return
		}
		d.containers[id] = &proxyContainer{name: r.URL.Query().Get("name"), version: traefikVersion}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"new"}`))
	case c != nil && action == "json":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id": id, "Image": "sha256:image", "State": map[string]any{"Running": c.running},
			"Config":          map[string]any{"Cmd": c.cmd, "Env": c.env, "Labels": map[string]string{traefikVersionLabel: c.version}},
			"Mounts":          []any{map[string]any{"Type": "volume", "Name": c.acme, "Destination": traefikACMEMount}},
			"NetworkSettings": map[string]any{"Networks": map[string]any{servicesNetwork: map[string]any{}}},
		})
	case c != nil && action == "stop":
		if call("stop") {
			c.running = false
			w.WriteHeader(http.StatusNoContent)
		}
	case c != nil && action == "start":
		if call("start") {
			c.running = true
			w.WriteHeader(http.StatusNoContent)
		}
	case c != nil && action == "rename":
		if call("rename") {
			c.name = r.URL.Query().Get("name")
			w.WriteHeader(http.StatusNoContent)
		}
	case c != nil && action == "archive" && r.Method == http.MethodGet:
		w.Header().Set("X-Docker-Container-Path-Stat", "e30=")
		_, _ = w.Write([]byte("certificates"))
	case c != nil && action == "archive":
		body, _ := io.ReadAll(r.Body)
		d.restored = string(body)
	case c != nil && r.Method == http.MethodDelete:
		if call("remove") {
			delete(d.containers, id)
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		_, _ = w.Write([]byte(`{}`))
	}
}

func (d *proxyDaemon) serving() (id, name string) {
	for i, c := range d.containers {
		if c.running {
			id, name = id+i, name+c.name
		}
	}
	return id, name
}

func TestUpdateTraefik(t *testing.T) {
	broken := errors.New("a site broke")
	for _, tc := range []struct {
		name, version, fail string
		verify              error
		custom              func(old *proxyContainer)
		failTimes           int
		prepare             error
		wantErr             bool
		wantServing         string
		wantStopped         bool // the old one was interrupted
	}{
		{name: "updates", version: "3.6.25", wantServing: "new", wantStopped: true},
		{name: "a site breaks", version: "3.6.25", verify: broken, wantErr: true, wantServing: "old", wantStopped: true},
		{name: "new one does not start", version: "3.6.25", fail: "start new", wantErr: true, wantServing: "old", wantStopped: true},
		{name: "new one is hard to remove", version: "3.6.25", fail: "remove new", failTimes: 1, verify: broken, wantErr: true, wantServing: "old", wantStopped: true},
		{name: "old one is hard to remove", version: "3.6.25", fail: "remove old", failTimes: 1, wantServing: "new", wantStopped: true},
		{name: "sites cannot be checked", version: "3.6.25", prepare: broken, wantErr: true, wantServing: "old"},
		{name: "old one cannot be removed", version: "3.6.25", fail: "remove old", wantErr: true, wantServing: "old", wantStopped: true},
		{name: "new one cannot be created", version: "3.6.25", fail: "create new", wantErr: true, wantServing: "old"},
		{name: "same version", version: traefikVersion, wantErr: true, wantServing: "old"},
		{name: "newer version", version: "4.0.0", wantErr: true, wantServing: "old"},
		{name: "unknown version", version: "", wantErr: true, wantServing: "old"},
		{name: "own option", version: "3.6.25", custom: func(c *proxyContainer) { c.cmd = append(c.cmd, "--api.dashboard=true") }, wantErr: true, wantServing: "old"},
		{name: "own variable", version: "3.6.25", custom: func(c *proxyContainer) { c.env = append(c.env, "CF_DNS_API_TOKEN=secret") }, wantErr: true, wantServing: "old"},
		{name: "own certificate volume", version: "3.6.25", custom: func(c *proxyContainer) { c.acme = "mine" }, wantErr: true, wantServing: "old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := newProxyDaemon(tc.version)
			d.fail, d.failTimes = tc.fail, tc.failTimes
			if tc.custom != nil {
				tc.custom(d.containers["old"])
			}
			err := newTestDockerManager(t, d).UpdateTraefik(context.Background(), func(context.Context) error {
				if id, _ := d.serving(); id != "old" {
					t.Errorf("sites looked at while %q serves", id)
				}
				return tc.prepare
			}, func(context.Context) error {
				if id, _ := d.serving(); id != "new" {
					t.Errorf("sites checked against %q", id)
				}
				return tc.verify
			})
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Errorf("shows a variable's value: %v", err)
			}
			if (err != nil) != tc.wantErr || tc.verify != nil && !errors.Is(err, tc.verify) {
				t.Fatalf("err = %v", err)
			}
			if id, name := d.serving(); id != tc.wantServing || name != traefikContainerName {
				t.Errorf("serving %q as %q, want %q (%v)", id, name, tc.wantServing, d.calls)
			}
			if got := slices.Contains(d.calls, "stop old"); got != tc.wantStopped {
				t.Errorf("old one stopped = %v, want %v", got, tc.wantStopped)
			}
			if tc.verify != nil && d.restored != "certificates" {
				t.Errorf("certificates put back: %q", d.restored)
			}
			if len(d.containers) != 1 && d.fail == "" {
				t.Errorf("left %d containers", len(d.containers))
			}
		})
	}
}

func TestInterruptedTraefikUpdateIsCleanedUp(t *testing.T) {
	for _, tc := range []struct {
		name    string
		oldLeft bool
		want    string
	}{
		{"before the new one was checked", true, "old"},
		{"after the old one was removed", false, "new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newProxyDaemon("3.6.25")
			d.containers["new"] = &proxyContainer{name: traefikNextName, version: traefikVersion, running: true, cmd: d.containers["old"].cmd, acme: traefikACMEVolume}
			d.containers["old"].running = false
			if !tc.oldLeft {
				delete(d.containers, "old")
			}
			if err := newTestDockerManager(t, d).EnsureTraefik(context.Background(), nil); err != nil {
				t.Fatal(err)
			}
			if id, name := d.serving(); id != tc.want || name != traefikContainerName || len(d.containers) != 1 {
				t.Errorf("serving %q as %q, %d containers (%v)", id, name, len(d.containers), d.calls)
			}
		})
	}
}

func TestNewerVersion(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"3.7.23", "3.6.25", true}, {"3.10.0", "3.9.9", true}, {"4.0.0", "3.9.9", true},
		{"3.7.23", "3.7.23", false}, {"3.7.23", "3.8.0", false}, {"3.7.23", "", false}, {"3.7.23", "3.7.0-rc.1", false},
	} {
		if got := newerVersion(tc.a, tc.b); got != tc.want {
			t.Errorf("newerVersion(%q, %q) = %v", tc.a, tc.b, got)
		}
	}
}

// TestRealTraefikUpdate swaps a real Traefik 3.6, forwards and back, on a
// throwaway Docker Engine:
//
//	CLANK_TEST_DOCKER=1 go test ./internal/docker -run TestRealTraefikUpdate -v
func TestRealTraefikUpdate(t *testing.T) {
	if os.Getenv("CLANK_TEST_DOCKER") == "" {
		t.Skip("set CLANK_TEST_DOCKER=1 to run against a real Docker Engine")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	m, err := NewManager()
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	refuseHostWithTraefik(ctx, t, m)
	const (
		oldImage = "traefik:v3.6.25"
		project  = "clank-project-traefik-update-test"
		app      = "clank-traefik-update-test"
	)
	must(m.PullImage(ctx, oldImage, nil, func(string) {}))
	must(m.EnsureNetwork(ctx, servicesNetwork))
	must(m.EnsureNetwork(ctx, project))
	t.Cleanup(func() {
		ctx := context.Background()
		for _, name := range []string{traefikContainerName, traefikNextName, app} {
			_ = m.forceRemoveContainer(ctx, name)
		}
		for _, name := range []string{servicesNetwork, project} {
			_, _ = m.RemoveNetworkIfEmpty(ctx, name)
		}
		_ = m.RemoveVolume(ctx, traefikACMEVolume)
	})

	ports, err := traefikPortBindings([]string{"127.0.0.2"})
	must(err)
	config, hostConfig, networks := traefikContainerConfig(ports)
	config.Image = oldImage
	created, err := m.createContainer(ctx, config, hostConfig, networks, traefikContainerName)
	must(err)
	must(m.ConnectToNetwork(ctx, created.ID, project, nil))
	must(m.StartContainer(ctx, created.ID))
	// Traefik's own ping page is a small app that needs no other image.
	site, err := m.createContainer(ctx, &container.Config{
		Image: oldImage,
		Cmd:   []string{"--ping=true", "--ping.entrypoint=web", "--entrypoints.web.address=:80"},
		Labels: map[string]string{
			"traefik.enable": "true", "traefik.docker.network": project,
			"traefik.http.routers.t.rule":                      "Host(`update.test`)",
			"traefik.http.services.t.loadbalancer.server.port": "80",
		},
	}, &container.HostConfig{}, &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{project: {}}}, app)
	must(err)
	must(m.StartContainer(ctx, site.ID))

	get := func() int {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1/ping", nil)
		req.Host = "update.test"
		resp, err := (&http.Client{Timeout: time.Second}).Do(req)
		if err != nil {
			return 0
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	waitForSite := func(context.Context) error {
		for range 100 {
			if get() == http.StatusOK {
				return nil
			}
			time.Sleep(100 * time.Millisecond)
		}
		return errors.New("the site does not answer")
	}
	expect := func(version string) {
		t.Helper()
		status, err := m.InspectTraefikConfig(ctx)
		must(err)
		if status.Version != version || !status.HasACMEConfig() || !slices.Contains(status.Networks, project) || status.missingBindIP([]string{"127.0.0.2"}) != "" {
			t.Fatalf("status = %+v, want version %s", status, version)
		}
		must(waitForSite(ctx))
	}
	expect("3.6.25")
	must(m.CopyToContainer(ctx, created.ID, traefikACMEMount, tarOf(t, "marker", "kept")))

	ready := func(context.Context) error { return nil }
	broken := errors.New("pretend a site broke")
	if err := m.UpdateTraefik(ctx, ready, func(ctx context.Context) error { return errors.Join(waitForSite(ctx), broken) }); !errors.Is(err, broken) {
		t.Fatalf("err = %v", err)
	}
	expect("3.6.25")

	start := time.Now()
	must(m.UpdateTraefik(ctx, ready, func(ctx context.Context) error {
		err := waitForSite(ctx)
		t.Logf("site answered again %s into the update", time.Since(start).Round(10*time.Millisecond))
		return err
	}))
	expect(traefikVersion)
	if err := m.UpdateTraefik(ctx, nil, nil); !errors.Is(err, ErrTraefikCurrent) {
		t.Fatalf("err = %v", err)
	}
	kept, err := m.CopyFromContainer(ctx, m.FindTraefikContainer(ctx), traefikACMEMount+"/marker")
	must(err)
	kept.Close()
}

// refuseHostWithTraefik stops a test before it touches a machine that has been a
// Clank server: these tests delete what they use, and its Traefik container,
// even a stopped one, and certificates have the same names.
func refuseHostWithTraefik(ctx context.Context, t *testing.T, m *Manager) {
	t.Helper()
	containers, err := m.listContainers(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range containers {
		if slices.Contains(c.Names, "/"+traefikContainerName) || slices.Contains(c.Names, "/"+traefikNextName) {
			t.Fatalf("this host already has %v, use a throwaway Docker Engine", c.Names)
		}
	}
	if exists, err := m.VolumeExists(ctx, traefikACMEVolume); err != nil || exists {
		t.Fatalf("this host already has certificates in %s (%v), use a throwaway Docker Engine", traefikACMEVolume, err)
	}
}

func tarOf(t *testing.T, name, content string) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}
