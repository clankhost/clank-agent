package sysinfo

import (
	"net"
	"slices"
	"testing"
	"time"
)

func TestSlowSysinfoCachingTTL(t *testing.T) {
	origNow := nowFunc
	origDocker := detectDockerFn
	origPub := detectPublicIPFn
	origTS := detectTailscaleFn
	t.Cleanup(func() {
		nowFunc = origNow
		detectDockerFn = origDocker
		detectPublicIPFn = origPub
		detectTailscaleFn = origTS
		dockerVersionMu.Lock()
		dockerVersionAt = time.Time{}
		dockerVersionMu.Unlock()
		slowNetMu.Lock()
		slowNetAt = time.Time{}
		slowNetMu.Unlock()
	})

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	nowFunc = func() time.Time { return now }

	dockerCalls, pubCalls, tsCalls := 0, 0, 0
	detectDockerFn = func() string { dockerCalls++; return "27.0.1" }
	detectPublicIPFn = func() string { pubCalls++; return "203.0.113.10" }
	detectTailscaleFn = func() (string, string, bool) { tsCalls++; return "100.64.0.1", "node.ts.net", true }

	// Reset caches
	dockerVersionMu.Lock()
	dockerVersionAt = time.Time{}
	dockerVersionMu.Unlock()
	slowNetMu.Lock()
	slowNetAt = time.Time{}
	slowNetMu.Unlock()

	_ = Collect()
	_ = Collect()
	if dockerCalls != 1 || pubCalls != 1 || tsCalls != 1 {
		t.Fatalf("expected cached calls (1,1,1), got (%d,%d,%d)", dockerCalls, pubCalls, tsCalls)
	}

	// Advance past 10-minute TTL
	now = now.Add(slowInfoCacheTTL + time.Second)
	_ = Collect()
	if dockerCalls != 2 || pubCalls != 2 || tsCalls != 2 {
		t.Fatalf("expected refreshed calls (2,2,2), got (%d,%d,%d)", dockerCalls, pubCalls, tsCalls)
	}
}

func TestTraefikBindIPs(t *testing.T) {
	for _, tc := range []struct {
		name string
		info NetworkInfo
		want []string
	}{
		{"no Tailscale", NetworkInfo{LANIPs: []string{"10.0.0.5"}, PublicInterfaceIPs: []string{"203.0.113.7"}}, nil},
		{"public and private interface", NetworkInfo{TailscaleIP: "100.64.0.1", LANIPs: []string{"10.0.0.5", "10.8.0.1"}, PublicInterfaceIPs: []string{"203.0.113.7"}}, []string{"203.0.113.7", "10.0.0.5"}},
		// The public IP belongs to the router: Docker cannot bind it.
		{"behind NAT", NetworkInfo{TailscaleIP: "100.64.0.1", LANIPs: []string{"10.0.0.5"}, PublicIP: "203.0.113.7"}, []string{"10.0.0.5"}},
	} {
		if got := tc.info.TraefikBindIPs(); !slices.Equal(got, tc.want) {
			t.Errorf("%s: TraefikBindIPs() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestIsPublicIP(t *testing.T) {
	for ip, want := range map[string]bool{
		"203.0.113.7": true, "10.0.0.5": false, "192.168.1.2": false, "100.100.1.1": false, "127.0.0.1": false, "169.254.1.1": false,
	} {
		if got := isPublicIP(net.ParseIP(ip).To4()); got != want {
			t.Errorf("isPublicIP(%s) = %v, want %v", ip, got, want)
		}
	}
}
