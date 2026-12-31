// Package proxyupdate updates Traefik without breaking the sites behind it.
//
// It looks at how every site answers before the update, and lets the update
// stand only if everything that worked still works after it.
package proxyupdate

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/clankhost/clank-agent/internal/docker"
)

const (
	probeTimeout  = 5 * time.Second
	maxProbes     = 16 // at the same time
	settleTimeout = 30 * time.Second
	retryInterval = time.Second
	// Reconnecting must not hold up deploys forever if Docker hangs.
	reconnectTimeout = time.Minute

	// No route matches this name, so any answer shows that Traefik is up.
	nobody = "clank-update-check.invalid"
)

var hostRuleRe = regexp.MustCompile("Host\\(`([^`]+)`\\)")

// Docker is the part of docker.Manager the updater needs.
type Docker interface {
	ListManagedContainers(ctx context.Context) ([]docker.ContainerInfo, error)
	UpdateTraefik(ctx context.Context, prepare, verify func(context.Context) error) error
}

// Updater runs one update at a time and remembers why the last one failed.
type Updater struct {
	// Reconnect attaches Traefik to the networks of all running apps.
	Reconnect func(context.Context)

	docker Docker
	probe  func(ctx context.Context, host string) answer
	settle time.Duration
	retry  time.Duration

	running sync.Mutex
	mu      sync.Mutex
	failure Failure
}

// Failure is why an update was undone, and which command asked for it.
type Failure struct {
	CommandID, Error string
}

func New(d Docker) *Updater {
	return &Updater{
		docker: d,
		probe:  probeLocal("127.0.0.1:80", "127.0.0.1:443"),
		settle: settleTimeout,
		retry:  retryInterval,
	}
}

// LastFailure describes the last update if it failed, and is empty otherwise.
func (u *Updater) LastFailure() Failure {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.failure
}

func (u *Updater) setFailure(f Failure) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.failure = f
}

// Update moves Traefik to the version tested with this agent. The previous
// version is running again if it returns an error.
func (u *Updater) Update(ctx context.Context, commandID string) error {
	if !u.running.TryLock() {
		return errors.New("a Traefik update is already running")
	}
	defer u.running.Unlock()
	u.setFailure(Failure{})

	err := u.update(ctx)
	if errors.Is(err, docker.ErrTraefikCurrent) {
		return nil
	}
	if err != nil {
		log.Printf("[proxy-update] %v", err)
		u.setFailure(Failure{CommandID: commandID, Error: err.Error()})
	}
	return err
}

func (u *Updater) update(ctx context.Context) error {
	var before map[string]answer
	// Asked right before the swap: sites can come and go while the new version
	// downloads, and that is not the update's fault.
	prepare := func(ctx context.Context) error {
		containers, err := u.docker.ListManagedContainers(ctx)
		if err != nil {
			return err
		}
		if !u.probe(ctx, nobody).responded() {
			return errors.New("traefik does not answer on this server, so an update could not be checked")
		}
		before = u.probeAll(ctx, siteHosts(containers))
		return ctx.Err() // cut short, the answers say nothing
	}
	err := u.docker.UpdateTraefik(ctx, prepare, func(ctx context.Context) error {
		u.reconnect(ctx)
		return u.waitForSites(ctx, before)
	})
	if before != nil {
		// Apps deployed during the swap may have joined the container that is gone.
		u.reconnect(context.WithoutCancel(ctx))
	}
	return err
}

func (u *Updater) reconnect(ctx context.Context) {
	if u.Reconnect == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, reconnectTimeout)
	defer cancel()
	u.Reconnect(ctx)
}

// waitForSites returns once everything that worked before works again.
func (u *Updater) waitForSites(ctx context.Context, before map[string]answer) error {
	ctx, cancel := context.WithTimeout(ctx, u.settle)
	defer cancel()
	left := []string{nobody}
	for host, a := range before {
		if a.works() || a.cert {
			left = append(left, host)
		}
	}
	slices.Sort(left)
	total := len(left) - 1
	for {
		after := u.probeAll(ctx, left)
		left = slices.DeleteFunc(left, func(host string) bool {
			if host == nobody {
				return after[host].responded()
			}
			return !after[host].worseThan(before[host])
		})
		left = u.withoutStopped(ctx, left)
		if len(left) == 0 {
			log.Printf("[proxy-update] All %d sites that worked before still work", total)
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("these did not come back: %s", summary(left))
		case <-time.After(u.retry):
		}
	}
}

// withoutStopped drops hosts whose app was stopped or deleted since the swap.
func (u *Updater) withoutStopped(ctx context.Context, hosts []string) []string {
	if len(hosts) == 0 {
		return hosts
	}
	containers, err := u.docker.ListManagedContainers(ctx)
	if err != nil {
		return hosts
	}
	current := siteHosts(containers)
	return slices.DeleteFunc(hosts, func(host string) bool {
		return host != nobody && !slices.Contains(current, host)
	})
}

func (u *Updater) probeAll(ctx context.Context, hosts []string) map[string]answer {
	answers := make(map[string]answer, len(hosts))
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, maxProbes)
	for _, host := range hosts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			a := u.probe(ctx, host)
			mu.Lock()
			defer mu.Unlock()
			answers[host] = a
		}()
	}
	wg.Wait()
	return answers
}

// answer is how a host responded. A status of 0 means it didn't.
type answer struct {
	http, https int
	cert        bool // the certificate served is for this host
}

func working(status int) bool {
	return status != 0 && status != http.StatusNotFound && status < 500
}

func (a answer) responded() bool { return a.http != 0 }
func (a answer) works() bool     { return working(a.http) || working(a.https) }

func (a answer) worseThan(before answer) bool {
	return working(before.http) && !working(a.http) ||
		working(before.https) && !working(a.https) ||
		before.cert && !a.cert
}

// probeLocal asks the local Traefik directly, because DNS or a CDN in front of
// a site could hide whether this server still answers for it.
func probeLocal(httpAddr, httpsAddr string) func(context.Context, string) answer {
	client := func(addr string) *http.Client {
		return &http.Client{
			Timeout:       probeTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{
				DisableKeepAlives: true, // every probe must reach the current Traefik
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, addr)
				},
				TLSClientConfig: &tls.Config{
					InsecureSkipVerify: true, //nolint:gosec // Local, sends nothing private, and looks at the certificate itself.
				},
			},
		}
	}
	plain, secure := client(httpAddr), client(httpsAddr)
	get := func(ctx context.Context, c *http.Client, url string) *http.Response {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil
		}
		req.Header.Set("User-Agent", "clank-agent")
		resp, err := c.Do(req)
		if err != nil {
			return nil
		}
		resp.Body.Close()
		return resp
	}
	return func(ctx context.Context, host string) answer {
		var a answer
		if resp := get(ctx, plain, "http://"+host+"/"); resp != nil {
			a.http = resp.StatusCode
		}
		if resp := get(ctx, secure, "https://"+host+"/"); resp != nil {
			a.https = resp.StatusCode
			certs := resp.TLS.PeerCertificates
			a.cert = len(certs) > 0 && certs[0].VerifyHostname(host) == nil && time.Now().Before(certs[0].NotAfter)
		}
		return a
	}
}

// siteHosts returns the hostnames that running containers are reached at.
func siteHosts(containers []docker.ContainerInfo) []string {
	var hosts []string
	for _, c := range containers {
		if c.State != "running" || c.Labels["traefik.enable"] != "true" {
			continue
		}
		for label, rule := range c.Labels {
			if !strings.HasPrefix(label, "traefik.http.routers.") || !strings.HasSuffix(label, ".rule") {
				continue
			}
			for _, m := range hostRuleRe.FindAllStringSubmatch(rule, -1) {
				hosts = append(hosts, strings.ToLower(m[1]))
			}
		}
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}

// summary names a few hosts, for a readable message.
func summary(hosts []string) string {
	const most = 3
	if len(hosts) <= most {
		return strings.Join(hosts, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(hosts[:most], ", "), len(hosts)-most)
}
