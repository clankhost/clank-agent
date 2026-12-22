package sysinfo

import (
	"net"
	"slices"
	"testing"
)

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
