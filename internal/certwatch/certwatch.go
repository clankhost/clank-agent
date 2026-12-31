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
	"fmt"
	"log"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/clankhost/clank-agent/internal/docker"
)

const (
	checkInterval = 5 * time.Second
	checkTimeout  = 5 * time.Second
	// A host that has its certificate is only looked at this often.
	recheckInterval = 10 * time.Minute

	// DNS is looked up on every check at first, then less often.
	eagerLookups   = 10 * time.Minute
	lookupInterval = time.Minute
	lookupTimeout  = 3 * time.Second
	maxLookups     = 8 // at the same time

	// New DNS addresses start a host's waits over, but no more often than this.
	startOverInterval = time.Hour

	// Every nudge requests all missing certificates, and Let's Encrypt allows
	// an account 300 requests in three hours. Leave most of that to deploys.
	requestWindow = 3 * time.Hour
	requestBudget = 100

	nudgeTimeout    = 15 * time.Second
	nudgeErrorDelay = time.Minute

	resolverSuffix = ".tls.certresolver"
)

// retryDelays are the waits before each retry; the last one repeats. Let's
// Encrypt allows five failures per hostname an hour and five certificates for
// the same hostname a week, so the waits grow quickly.
var retryDelays = []time.Duration{
	15 * time.Second, // Traefik's own request is over by then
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
	EndTraefikNudge(ctx context.Context) error
}

type hostState struct {
	missing    bool
	next       time.Time       // next retry, or next look at a good certificate
	started    time.Time       // when the waits last started over
	retries    int             // since then
	addrs      map[string]bool // every address DNS has given, empty until it resolves
	nextLookup time.Time
}

type nudge struct {
	at       time.Time
	requests int
}

// Watcher retries certificates for the hosts of running containers.
type Watcher struct {
	docker  Docker
	now     func() time.Time
	lookup  func(ctx context.Context, host string) ([]string, error)
	hasCert func(ctx context.Context, host string) (ok, known bool)
	hosts   map[string]*hostState
	nudges  []nudge // within requestWindow
	nudged  bool    // a nudge may have left something to clean up
}

func New(d Docker) *Watcher {
	return &Watcher{
		docker:  d,
		now:     time.Now,
		lookup:  net.DefaultResolver.LookupHost,
		hasCert: servedCertCovers,
		hosts:   map[string]*hostState{},
		nudged:  true, // maybe by the agent before this one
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

	var missing []string
	for _, host := range wanted {
		if ctx.Err() != nil || !w.checkCert(ctx, host) {
			return // Traefik isn't answering, so a retry can't help.
		}
		if w.hosts[host].missing {
			missing = append(missing, host)
		}
	}
	if len(missing) == 0 {
		w.endNudge(ctx)
		return
	}
	w.checkDNS(ctx, missing)

	now := w.now()
	var due []string
	for _, host := range missing {
		// Without DNS every attempt would fail, so wait for it to appear.
		if st := w.hosts[host]; len(st.addrs) > 0 && !now.Before(st.next) {
			due = append(due, host)
		}
	}
	if len(due) == 0 || !w.withinBudget(len(missing)) {
		return
	}

	log.Printf("[certs] No HTTPS certificate yet for %s, asking Traefik to try again", summary(due))
	w.nudged = true
	nudgeCtx, cancel := context.WithTimeout(ctx, nudgeTimeout)
	defer cancel()
	if err := w.docker.NudgeTraefik(nudgeCtx); err != nil {
		log.Printf("[certs] Could not make Traefik retry: %v", err)
		for _, host := range due {
			w.hosts[host].next = now.Add(nudgeErrorDelay)
		}
		return
	}
	// Traefik has now retried all of them, not only the ones that were due.
	w.nudges = append(w.nudges, nudge{at: now, requests: len(missing)})
	for _, host := range missing {
		st := w.hosts[host]
		if now.Sub(st.started) < retryDelays[0] {
			continue // its first request may still be running, and that one stands
		}
		st.retries = min(st.retries+1, len(retryDelays)-1)
		st.next = now.Add(retryDelays[st.retries])
	}
}

func (w *Watcher) endNudge(ctx context.Context) {
	if !w.nudged {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, nudgeTimeout)
	defer cancel()
	if err := w.docker.EndTraefikNudge(ctx); err != nil {
		log.Printf("[certs] Could not clean up after a retry: %v", err)
		return
	}
	w.nudged = false
}

// checkCert updates whether host has its certificate. It returns false when
// Traefik didn't answer.
func (w *Watcher) checkCert(ctx context.Context, host string) bool {
	st := w.hosts[host]
	if st != nil && !st.missing && w.now().Before(st.next) {
		return true
	}
	checkCtx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	ok, known := w.hasCert(checkCtx, host)
	switch {
	case !known:
		return false
	case ok:
		if st != nil && st.missing {
			log.Printf("[certs] HTTPS certificate ready for %s", host)
		}
		w.hosts[host] = &hostState{next: w.now().Add(recheckInterval)}
	case st == nil || !st.missing:
		st = &hostState{missing: true, addrs: map[string]bool{}}
		st.startOver(w.now())
		w.hosts[host] = st
	}
	return true
}

// checkDNS looks up the hosts whose turn it is and starts the waits over for
// those that point somewhere new.
func (w *Watcher) checkDNS(ctx context.Context, hosts []string) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout*2)
	defer cancel()

	now := w.now()
	var wg sync.WaitGroup
	slots := make(chan struct{}, maxLookups)
	for _, host := range hosts {
		st := w.hosts[host]
		if now.Before(st.nextLookup) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			if ctx.Err() != nil {
				return // out of time, look it up on the next check
			}
			lookupCtx, cancel := context.WithTimeout(ctx, lookupTimeout)
			defer cancel()
			addrs, err := w.lookup(lookupCtx, host)
			if now.Sub(st.started) >= eagerLookups {
				st.nextLookup = now.Add(lookupInterval)
			}
			if err == nil {
				st.resolved(now, addrs)
			}
		}()
	}
	wg.Wait()
}

// withinBudget reports whether asking for this many certificates again stays
// well below Let's Encrypt's limit for the account.
func (w *Watcher) withinBudget(requests int) bool {
	w.nudges = slices.DeleteFunc(w.nudges, func(n nudge) bool {
		return w.now().Sub(n.at) >= requestWindow
	})
	if len(w.nudges) == 0 {
		return true
	}
	for _, n := range w.nudges {
		requests += n.requests
	}
	return requests <= requestBudget
}

func (st *hostState) startOver(now time.Time) {
	st.started = now
	st.retries = 0
	st.next = now.Add(retryDelays[0])
}

// resolved records a DNS answer. Waits from before DNS was set or changed don't
// apply any more. Some names rotate between addresses, so only an answer with
// nothing but new ones counts as a change.
func (st *hostState) resolved(now time.Time, addrs []string) {
	if len(addrs) == 0 {
		return
	}
	first := len(st.addrs) == 0
	changed := !slices.ContainsFunc(addrs, func(a string) bool { return st.addrs[a] })
	for _, a := range addrs {
		st.addrs[a] = true
	}
	if first || changed && now.Sub(st.started) >= startOverInterval {
		st.startOver(now)
	}
}

// summary names a few hosts, for a readable log line.
func summary(hosts []string) string {
	const most = 3
	if len(hosts) <= most {
		return strings.Join(hosts, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(hosts[:most], ", "), len(hosts)-most)
}

// certHosts returns the hostnames running containers want a certificate for.
func certHosts(containers []docker.ContainerInfo) []string {
	var hosts []string
	for _, c := range containers {
		if c.State != "running" || c.Labels["traefik.enable"] != "true" {
			continue
		}
		for label, resolver := range c.Labels {
			router, ok := strings.CutSuffix(label, resolverSuffix)
			// The label is empty when an image tried to set it.
			if !ok || resolver == "" || !strings.HasPrefix(router, "traefik.http.routers.") {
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
