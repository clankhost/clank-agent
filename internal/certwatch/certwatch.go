// Package certwatch gets HTTPS certificates that Traefik gave up on.
//
// Traefik asks Let's Encrypt for a certificate when its routes change. If that
// request fails (Let's Encrypt has a hiccup, or DNS doesn't point here yet) it
// doesn't ask again until the routes change for some other reason, and visitors
// see a certificate warning until then.
package certwatch

import (
	"context"
	"crypto/tls"
	"log"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/clankhost/clank-agent/internal/docker"
)

const (
	checkInterval = 10 * time.Second
	// A host that already has its certificate is only looked at this often.
	recheckInterval = 10 * time.Minute
	checkTimeout    = 5 * time.Second
	// Changing DNS starts the waits over, but no more often than this.
	startOverInterval = time.Hour
	resolverSuffix    = ".tls.certresolver"
)

// retryDelays are the waits before each retry; the last one repeats. Let's
// Encrypt allows five failures per hostname an hour and five certificates for
// the same hostname a week, so the waits grow quickly.
var retryDelays = []time.Duration{
	20 * time.Second,
	time.Minute,
	5 * time.Minute,
	30 * time.Minute,
	2 * time.Hour,
	6 * time.Hour,
}

var hostRuleRe = regexp.MustCompile("Host\\(`([^`]+)`\\)")

// Docker is the part of docker.Manager the watcher needs.
type Docker interface {
	ListManagedContainers(ctx context.Context) ([]docker.ContainerInfo, error)
	NudgeTraefik(ctx context.Context) error
}

type hostState struct {
	missing bool
	addrs   string    // where DNS last pointed, empty until it resolves
	started time.Time // when the waits last started over
	retries int       // since then
	next    time.Time // next retry, or next look at a good certificate
}

// Watcher retries certificates for the hosts of running containers.
type Watcher struct {
	docker  Docker
	now     func() time.Time
	lookup  func(ctx context.Context, host string) ([]string, error)
	hasCert func(ctx context.Context, host string) (ok, known bool)
	hosts   map[string]*hostState
}

func New(d Docker) *Watcher {
	return &Watcher{
		docker:  d,
		now:     time.Now,
		lookup:  net.DefaultResolver.LookupHost,
		hasCert: servedCertCovers,
		hosts:   map[string]*hostState{},
	}
}

// Run checks until ctx is cancelled.
func (w *Watcher) Run(ctx context.Context) {
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.check(ctx)
		}
	}
}

func (w *Watcher) check(ctx context.Context) {
	listCtx, cancel := context.WithTimeout(ctx, checkTimeout)
	containers, err := w.docker.ListManagedContainers(listCtx)
	cancel()
	if err != nil {
		return // Docker is unavailable; other parts of the agent report that.
	}

	wanted := certHosts(containers)
	for host := range w.hosts {
		if !slices.Contains(wanted, host) {
			delete(w.hosts, host)
		}
	}

	var due []string
	for _, host := range wanted {
		if ctx.Err() != nil {
			return
		}
		if w.retryDue(ctx, host) {
			due = append(due, host)
		}
	}
	if len(due) == 0 {
		return
	}
	// One nudge makes Traefik retry every missing certificate.
	log.Printf("[certs] No HTTPS certificate yet for %s, asking Traefik to try again", strings.Join(due, ", "))
	if err := w.docker.NudgeTraefik(ctx); err != nil {
		log.Printf("[certs] Could not make Traefik retry: %v", err)
	}
}

// retryDue reports whether host has no certificate and its wait is over.
func (w *Watcher) retryDue(ctx context.Context, host string) bool {
	st := w.hosts[host]
	if st != nil && !st.missing && w.now().Before(st.next) {
		return false
	}

	checkCtx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	ok, known := w.hasCert(checkCtx, host)
	if !known {
		return false // Traefik isn't answering, so a retry can't help.
	}
	if ok {
		if st != nil && st.missing {
			log.Printf("[certs] HTTPS certificate ready for %s", host)
		}
		w.hosts[host] = &hostState{next: w.now().Add(recheckInterval)}
		return false
	}

	if st == nil || !st.missing {
		st = &hostState{missing: true}
		w.hosts[host] = st
		w.startOver(st)
	}

	// Without DNS every attempt would fail, so wait for it to appear.
	addrs, err := w.lookup(checkCtx, host)
	if err != nil || len(addrs) == 0 {
		return false
	}
	slices.Sort(addrs)
	if joined := strings.Join(addrs, ","); joined != st.addrs {
		// DNS was just set or changed, so waits from before don't apply. Some
		// names get different addresses on every lookup; don't restart for those.
		if st.addrs == "" || w.now().Sub(st.started) >= startOverInterval {
			w.startOver(st)
		}
		st.addrs = joined
	}
	if w.now().Before(st.next) {
		return false
	}
	st.retries++
	st.next = w.now().Add(retryDelays[min(st.retries, len(retryDelays)-1)])
	return true
}

func (w *Watcher) startOver(st *hostState) {
	st.started = w.now()
	st.retries = 0
	st.next = st.started.Add(retryDelays[0])
}

// certHosts returns the hostnames running containers want a certificate for.
func certHosts(containers []docker.ContainerInfo) []string {
	var hosts []string
	for _, c := range containers {
		if c.State != "running" {
			continue
		}
		for label := range c.Labels {
			router, ok := strings.CutSuffix(label, resolverSuffix)
			if !ok || !strings.HasPrefix(router, "traefik.http.routers.") {
				continue
			}
			for _, m := range hostRuleRe.FindAllStringSubmatch(c.Labels[router+".rule"], -1) {
				hosts = append(hosts, strings.ToLower(m[1]))
			}
		}
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}

// servedCertCovers reports whether the local Traefik serves a certificate for
// host. Without one it serves its own default certificate, which covers no real
// hostname. known is false when there was no answer.
func servedCertCovers(ctx context.Context, host string) (ok, known bool) {
	return certCovers(ctx, "127.0.0.1:443", host)
}

func certCovers(ctx context.Context, addr, host string) (ok, known bool) {
	dialer := tls.Dialer{Config: &tls.Config{
		ServerName:         host,
		InsecureSkipVerify: true, //nolint:gosec // Only looks at which certificate is served; sends nothing.
	}}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false, false
	}
	defer conn.Close()
	certs := conn.(*tls.Conn).ConnectionState().PeerCertificates
	return len(certs) > 0 && certs[0].VerifyHostname(host) == nil && time.Now().Before(certs[0].NotAfter), true
}
