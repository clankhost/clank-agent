package sysinfo

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/mem"
)

const slowInfoCacheTTL = 10 * time.Minute

var (
	dockerVersionMu     sync.Mutex
	cachedDockerVersion string
	dockerVersionAt     time.Time
	detectDockerFn      = detectDockerUncached
	nowFunc             = time.Now
)

// Info holds collected system information.
// This is a local struct that gets mapped to the proto SystemInfo
// to avoid leaking proto types through the codebase.
type Info struct {
	Hostname              string
	OS                    string
	Arch                  string
	CPUCores              int64
	MemoryBytes           int64
	DockerVersion         string
	AgentVersion          string
	LANIPs                []string
	PublicIP              string
	TailscaleIP           string
	TailscaleHostname     string
	TailscaleCLIAvailable bool

	// Filled in by the agent, see proxyupdate.
	ProxyVersion         string
	ProxyLatestVersion   string
	ProxyUpdateError     string
	ProxyUpdateCommandID string
}

// ContainerStatus describes a managed container (for heartbeat reporting).
type ContainerStatus struct {
	ContainerID string
	Name        string
	State       string
	Image       string
}

// Collect gathers system information from the host.
func Collect() *Info {
	hostname, _ := os.Hostname()

	var memBytes int64
	if v, err := mem.VirtualMemory(); err == nil {
		memBytes = int64(v.Total)
	}

	netInfo := CollectNetworkInfo()

	return &Info{
		Hostname:              hostname,
		OS:                    runtime.GOOS,
		Arch:                  runtime.GOARCH,
		CPUCores:              int64(runtime.NumCPU()),
		MemoryBytes:           memBytes,
		DockerVersion:         detectDocker(),
		LANIPs:                netInfo.LANIPs,
		PublicIP:              netInfo.PublicIP,
		TailscaleIP:           netInfo.TailscaleIP,
		TailscaleHostname:     netInfo.TailscaleHostname,
		TailscaleCLIAvailable: netInfo.TailscaleCLIAvailable,
	}
}

func detectDocker() string {
	dockerVersionMu.Lock()
	if !dockerVersionAt.IsZero() && nowFunc().Sub(dockerVersionAt) < slowInfoCacheTTL {
		v := cachedDockerVersion
		dockerVersionMu.Unlock()
		return v
	}
	dockerVersionMu.Unlock()

	v := detectDockerFn()

	dockerVersionMu.Lock()
	cachedDockerVersion = v
	dockerVersionAt = nowFunc()
	dockerVersionMu.Unlock()
	return v
}

func detectDockerUncached() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Version}}").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
