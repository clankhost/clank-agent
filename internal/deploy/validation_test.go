package deploy

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/clankhost/clank-agent/internal/docker"
)

func TestNormalizeHealthCheckPath(t *testing.T) {
	valid := map[string]string{
		"":                "",
		"/health":         "/health",
		"health":          "/health", // legacy: leading slash added
		"/healthz?full=1": "/healthz?full=1",
		"/api/v1/status":  "/api/v1/status",
		"/a?next=//x":     "/a?next=//x", // "//" only matters in the path
	}
	for in, want := range valid {
		got, err := normalizeHealthCheckPath(in)
		if err != nil || got != want {
			t.Errorf("normalizeHealthCheckPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}

	invalid := []string{
		"//evil.example/x",     // scheme-relative host
		"/@evil.example",       // userinfo
		"http://evil.example/", // becomes /http://... which contains //
		"/a#frag",              // fragment
		"/a b",                 // whitespace
		"/a\r\nHost: evil",     // header injection
		"/a\x00",               // control char
		`/a\b`,                 // backslash
		"/" + strings.Repeat("a", maxHealthCheckPathLen),
	}
	for _, in := range invalid {
		if got, err := normalizeHealthCheckPath(in); err == nil {
			t.Errorf("normalizeHealthCheckPath(%q) = %q, want error", in, got)
		}
	}
}

func TestBuildHealthURLKeepsHostFixed(t *testing.T) {
	cases := []struct {
		ip, path, want string
	}{
		{"10.0.0.5", "/health?x=1", "http://10.0.0.5:8080/health?x=1"},
		{"10.0.0.5", "", "http://10.0.0.5:8080/"},
		{"fd00::1", "/healthz", "http://[fd00::1]:8080/healthz"},
	}
	for _, tc := range cases {
		got, err := buildHealthURL(tc.ip, 8080, tc.path)
		if err != nil || got != tc.want {
			t.Errorf("buildHealthURL(%q, %q) = %q, %v; want %q", tc.ip, tc.path, got, err, tc.want)
		}
	}
	for _, bad := range []string{"//evil.example/", "/@evil.example", "/x#y"} {
		if got, err := buildHealthURL("10.0.0.5", 8080, bad); err == nil {
			t.Errorf("buildHealthURL(%q) = %q, want error", bad, got)
		}
	}
}

const injectedPrefix = "/x`) || Host(`victim.example`) || PathPrefix(`/zzzz"

func TestValidTailscalePathPrefix(t *testing.T) {
	for _, p := range []string{"/myapp", "/a/b-c_d.e~f", "/svc/"} {
		if !validTailscalePathPrefix(p) {
			t.Errorf("validTailscalePathPrefix(%q) = false, want true", p)
		}
	}
	for _, p := range []string{
		injectedPrefix, "/", "", "myapp", "/a b", "/../etc", "/a/..", "/a`b", "/a)b", "/a|b",
		"/" + strings.Repeat("a", 129),
	} {
		if validTailscalePathPrefix(p) {
			t.Errorf("validTailscalePathPrefix(%q) = true, want false", p)
		}
	}
}

func TestEndpointLabelsRejectInjectedPathPrefix(t *testing.T) {
	labels := map[string]string{}
	generateEndpointLabelsWithNamespace(labels, "clank-p-app", 8080, []EndpointInfo{
		{EndpointID: "ep-evil", Provider: "private_tailscale_https", Hostname: "box.tail1234.ts.net", PathPrefix: injectedPrefix},
		{EndpointID: "ep-ok", Provider: "private_tailscale_https", Hostname: "box.tail1234.ts.net", PathPrefix: "/app"},
	})
	for k, v := range labels {
		if strings.Contains(v, "victim.example") || strings.Contains(k, "-ep0") {
			t.Fatalf("injected endpoint produced label %s=%s", k, v)
		}
	}
	if got := labels["traefik.http.routers.clank-p-app-ep1.rule"]; got != "Host(`box.tail1234.ts.net`) && PathPrefix(`/app`)" {
		t.Fatalf("valid endpoint rule = %q", got)
	}
}

func TestSelectTraefikProbeTargetSkipsInvalidPrefix(t *testing.T) {
	host, path := selectTraefikProbeTarget(DeployOpts{Endpoints: []EndpointInfo{
		{Provider: "private_tailscale_https", Hostname: "box.ts.net", PathPrefix: injectedPrefix},
	}}, "/health")
	if host != "" || path != "" {
		t.Fatalf("probe target = (%q, %q), want none for an invalid prefix", host, path)
	}
}

func newValidationDeployer(fake *fakeDeployDocker, traefikEndpoint string) *Deployer {
	return &Deployer{
		docker:              fake,
		traefikEndpoint:     traefikEndpoint,
		traefikReadyTimeout: 50 * time.Millisecond,
		traefikPollInterval: 10 * time.Millisecond,
		crashCheckDelay:     -1,
		cutoverDelay:        -1,
	}
}

func newValidationFake(ip string) *fakeDeployDocker {
	return &fakeDeployDocker{
		containers:     map[string]docker.ContainerRef{},
		labels:         map[string]map[string]string{},
		newContainerID: "new-container-01",
		containerIP:    ip,
	}
}

func TestDeployRejectsUnsafeInputsBeforeStartingAnything(t *testing.T) {
	cases := map[string]DeployOpts{
		"reserved volume": {Volumes: []docker.VolumeMount{{Name: "clank-acme", MountPath: "/x"}}},
		"backups volume":  {Volumes: []docker.VolumeMount{{Name: "clank-backups", MountPath: "/x"}}},
		"health path":     {HealthConfig: HealthConfig{Path: "//evil.example/"}},
	}
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			fake := newValidationFake("127.0.0.1")
			opts.DeploymentID = "dep-12345678"
			opts.ServiceSlug = "app"
			opts.ImageTag = "clank-app:v1"
			opts.Port = 8080
			_, err := newValidationDeployer(fake, "http://127.0.0.1:1").Deploy(context.Background(), opts, func(string, string, string, string) {})
			if err == nil {
				t.Fatal("Deploy succeeded, want validation error")
			}
			if fake.runCalled {
				t.Fatal("container started despite invalid input")
			}
		})
	}
}

func TestDeployPrivateServiceWithoutDomainDisablesTraefik(t *testing.T) {
	ip, port, srv := startHealthTestServer(t)
	for _, tc := range []struct {
		name        string
		opts        DeployOpts
		wantEnabled string
	}{
		{"private via control env", DeployOpts{Env: map[string]string{"__CLANK_PRIVATE": "true"}}, "false"},
		{"private via opts", DeployOpts{Private: true}, "false"},
		{"private with domain still routes", DeployOpts{Private: true, Domains: []string{"app.example.com"}}, "true"},
		{"public default keeps sslip routes", DeployOpts{}, "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newValidationFake(ip)
			opts := tc.opts
			opts.DeploymentID = "dep-12345678"
			opts.ServiceSlug = "app"
			opts.ImageTag = "clank-app:v1"
			opts.Port = port
			opts.LANIPs = []string{"192.168.1.10"}
			opts.HealthConfig = HealthConfig{Path: "/health", Retries: 1, TimeoutSeconds: 2}
			if _, err := newValidationDeployer(fake, srv.URL).Deploy(context.Background(), opts, func(string, string, string, string) {}); err != nil {
				t.Fatalf("Deploy: %v", err)
			}
			if len(fake.runOpts) != 1 {
				t.Fatalf("runOpts = %d, want 1", len(fake.runOpts))
			}
			labels := fake.runOpts[0].Labels
			if labels["traefik.enable"] != tc.wantEnabled {
				t.Fatalf("traefik.enable = %q, want %q (labels %v)", labels["traefik.enable"], tc.wantEnabled, labels)
			}
			if tc.wantEnabled == "false" {
				for k := range labels {
					if strings.HasPrefix(k, "traefik.") && k != "traefik.enable" {
						t.Errorf("private service kept routing label %s", k)
					}
				}
			}
			if _, leaked := fake.runOpts[0].Env["__CLANK_PRIVATE"]; leaked {
				t.Error("__CLANK_PRIVATE leaked into the container environment")
			}
		})
	}
}
