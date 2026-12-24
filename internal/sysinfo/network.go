package sysinfo

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	slowNetMu             sync.Mutex
	cachedPublicIP        string
	cachedTailscaleIP     string
	cachedTailscaleHost   string
	cachedTailscaleCLI    bool
	slowNetAt             time.Time
	detectPublicIPFn      = detectPublicIPUncached
	detectTailscaleFn     = detectTailscaleUncached
)

// NetworkInfo holds discovered network addresses.
type NetworkInfo struct {
	LANIPs                []string
	PublicInterfaceIPs    []string // public IPv4 addresses held by a local interface
	PublicIP              string
	TailscaleIP           string
	TailscaleHostname     string
	TailscaleCLIAvailable bool
}

// TraefikBindIPs returns the IP addresses Traefik should bind ports 80/443 to.
// When Tailscale is present, binding to 0.0.0.0 can fail because tailscaled
// already holds port 443 on its IP. In that case we bind to the public
// addresses on the server's own interfaces plus its primary LAN IP.
// Other private addresses are left out: Docker refuses to start a container if
// any of its bind addresses is missing, and virtual interfaces come and go.
// Returns nil when 0.0.0.0 is safe (no Tailscale detected) or nothing is known.
func (n NetworkInfo) TraefikBindIPs() []string {
	if n.TailscaleIP == "" {
		return nil
	}
	ips := slices.Clone(n.PublicInterfaceIPs)
	if len(n.LANIPs) > 0 {
		ips = append(ips, n.LANIPs[0])
	}
	return ips
}

// CollectNetworkInfo enumerates LAN IPs, detects public IP, and detects Tailscale.
// Local interface enumeration runs on every call; slow external/CLI probes
// (PublicIP and Tailscale) are cached with a 10-minute TTL.
func CollectNetworkInfo() NetworkInfo {
	info := NetworkInfo{}
	info.LANIPs, info.PublicInterfaceIPs = collectInterfaceIPs()
	info.PublicIP, info.TailscaleIP, info.TailscaleHostname, info.TailscaleCLIAvailable = cachedSlowNetworkInfo()
	return info
}

func cachedSlowNetworkInfo() (publicIP, tsIP, tsHost string, tsCLI bool) {
	slowNetMu.Lock()
	if !slowNetAt.IsZero() && nowFunc().Sub(slowNetAt) < slowInfoCacheTTL {
		publicIP = cachedPublicIP
		tsIP = cachedTailscaleIP
		tsHost = cachedTailscaleHost
		tsCLI = cachedTailscaleCLI
		slowNetMu.Unlock()
		return
	}
	slowNetMu.Unlock()

	publicIP = detectPublicIPFn()
	tsIP, tsHost, tsCLI = detectTailscaleFn()

	slowNetMu.Lock()
	cachedPublicIP = publicIP
	cachedTailscaleIP = tsIP
	cachedTailscaleHost = tsHost
	cachedTailscaleCLI = tsCLI
	slowNetAt = nowFunc()
	slowNetMu.Unlock()
	return
}

// collectInterfaceIPs returns the private and public IPv4 addresses of this
// host, excluding loopback and Docker/veth interfaces.
func collectInterfaceIPs() (lan, public []string) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, nil
	}

	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		if isDockerInterface(iface.Name) {
			continue
		}

		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipNet.IP.To4()
			if ip == nil {
				continue // skip IPv6
			}
			if isPrivateIP(ip) {
				lan = append(lan, ip.String())
			} else if isPublicIP(ip) {
				public = append(public, ip.String())
			}
		}
	}
	return lan, public
}

// cgnatRange is carrier-grade NAT space, which Tailscale assigns addresses from.
var cgnatRange = net.IPNet{IP: net.IP{100, 64, 0, 0}, Mask: net.CIDRMask(10, 32)}

// isPublicIP reports whether an IPv4 address is reachable from the internet.
func isPublicIP(ip net.IP) bool {
	return ip.IsGlobalUnicast() && !isPrivateIP(ip) && !cgnatRange.Contains(ip)
}

// isDockerInterface returns true for Docker bridge and veth interfaces.
func isDockerInterface(name string) bool {
	if name == "docker0" {
		return true
	}
	if strings.HasPrefix(name, "br-") {
		return true
	}
	if strings.HasPrefix(name, "veth") {
		return true
	}
	return false
}

// isPrivateIP checks if an IPv4 address is in RFC 1918 private ranges.
func isPrivateIP(ip net.IP) bool {
	private := []net.IPNet{
		{IP: net.IP{10, 0, 0, 0}, Mask: net.CIDRMask(8, 32)},
		{IP: net.IP{172, 16, 0, 0}, Mask: net.CIDRMask(12, 32)},
		{IP: net.IP{192, 168, 0, 0}, Mask: net.CIDRMask(16, 32)},
	}
	for _, n := range private {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// detectPublicIP queries an external service to discover the host's
// public IPv4 address. Returns "" on any failure (timeout, no internet, etc).
// Uses a short timeout to avoid blocking heartbeats on slow networks.
func detectPublicIPUncached() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.ipify.org", nil)
	if err != nil {
		return ""
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return ""
	}
	ip := strings.TrimSpace(string(body))
	// Basic validation: must parse as an IP
	if net.ParseIP(ip) == nil {
		return ""
	}
	return ip
}

// tailscaleStatus is the minimal subset of `tailscale status --json`.
type tailscaleStatus struct {
	Self struct {
		TailscaleIPs []string `json:"TailscaleIPs"`
		DNSName      string   `json:"DNSName"`
	} `json:"Self"`
}

// detectTailscale checks whether the tailscale CLI is on the PATH,
// and if so runs `tailscale status --json` to extract the node's
// first IP and DNS name. The cliAvailable flag distinguishes "not
// installed" from "installed but disconnected".
func detectTailscaleUncached() (ip, hostname string, cliAvailable bool) {
	if _, err := exec.LookPath("tailscale"); err != nil {
		return "", "", false
	}
	cliAvailable = true

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json").Output()
	if err != nil {
		return "", "", true // CLI exists but tailscale not running/connected
	}

	var status tailscaleStatus
	if err := json.Unmarshal(out, &status); err != nil {
		return "", "", true
	}

	if len(status.Self.TailscaleIPs) > 0 {
		ip = status.Self.TailscaleIPs[0]
	}
	hostname = strings.TrimSuffix(status.Self.DNSName, ".")
	return ip, hostname, true
}
