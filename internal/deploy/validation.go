package deploy

import (
	"fmt"
	"log"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// maxHealthCheckPathLen bounds health_check_path; it is copied into Traefik
// labels and probe URLs.
const maxHealthCheckPathLen = 512

// normalizeHealthCheckPath validates a health_check_path from the control
// plane and returns it in canonical form ("" stays ""). A path without a
// leading slash is accepted for backward compatibility and gets one.
//
// The path is used to build probe URLs against container IPs, so anything that
// could change the URL's authority or structure is refused: "//" (scheme-
// relative host), "@" (userinfo), "#" (fragment), "\" and whitespace or control
// characters. A query string is allowed.
func normalizeHealthCheckPath(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if len(raw) > maxHealthCheckPathLen {
		return "", fmt.Errorf("health check path is longer than %d characters", maxHealthCheckPathLen)
	}
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", fmt.Errorf("health check path %q contains whitespace or control characters", raw)
		}
	}
	if strings.ContainsAny(raw, "@#\\`") {
		return "", fmt.Errorf("health check path %q contains a disallowed character (@, #, \\ or `)", raw)
	}
	p := raw
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	pathPart := p
	if i := strings.IndexByte(p, '?'); i >= 0 {
		pathPart = p[:i]
	}
	if strings.Contains(pathPart, "//") {
		return "", fmt.Errorf("health check path %q must not contain //", raw)
	}
	// It must survive a URL round trip as a plain path (no scheme, no host).
	u, err := url.Parse(p)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Fragment != "" {
		return "", fmt.Errorf("health check path %q is not a valid URL path", raw)
	}
	return p, nil
}

// buildHealthURL builds the probe URL for a container from its IP, port and a
// health path, assembling it with url.URL so the path can never alter the host.
func buildHealthURL(ip string, port int, healthPath string) (string, error) {
	p, err := normalizeHealthCheckPath(healthPath)
	if err != nil {
		return "", err
	}
	if p == "" {
		p = "/"
	}
	pathPart, rawQuery, _ := strings.Cut(p, "?")
	u := url.URL{
		Scheme:   "http",
		Host:     net.JoinHostPort(ip, strconv.Itoa(port)),
		Path:     pathPart,
		RawQuery: rawQuery,
	}
	return u.String(), nil
}

// tailscalePathPrefixRe is the only shape a Tailscale path prefix may take. It
// is interpolated into a backtick-quoted Traefik rule, so backticks, quotes,
// parentheses, spaces and "|" / "&" (rule operators) must never get through.
var tailscalePathPrefixRe = regexp.MustCompile(`^/[A-Za-z0-9._~/-]{1,128}$`)

// validTailscalePathPrefix reports whether prefix is safe to use in Traefik
// rules, middlewares and probe paths.
func validTailscalePathPrefix(prefix string) bool {
	return tailscalePathPrefixRe.MatchString(prefix) && !strings.Contains(prefix, "..")
}

// sanitizeEndpoints drops endpoints whose path prefix is unsafe. Dropping the
// whole endpoint (rather than routing the bare hostname) keeps a malformed
// prefix from silently widening what the route exposes.
func sanitizeEndpoints(endpoints []EndpointInfo, onLog func(string)) []EndpointInfo {
	if len(endpoints) == 0 {
		return endpoints
	}
	out := make([]EndpointInfo, 0, len(endpoints))
	for _, ep := range endpoints {
		if ep.PathPrefix != "" && !validTailscalePathPrefix(ep.PathPrefix) {
			msg := fmt.Sprintf("Ignoring endpoint %s: invalid path prefix %q (allowed: /[A-Za-z0-9._~/-], max 128 chars)", ep.EndpointID, ep.PathPrefix)
			log.Print(msg)
			if onLog != nil {
				onLog(msg)
			}
			continue
		}
		out = append(out, ep)
	}
	return out
}

// hasRoutableHost reports whether a deploy carries any public domain or
// endpoint hostname that Traefik should route.
func hasRoutableHost(domains []string, endpoints []EndpointInfo) bool {
	for _, d := range domains {
		if safeDomainRe.MatchString(d) && len(d) <= 253 {
			return true
		}
	}
	for _, ep := range endpoints {
		// Tailscale endpoints may resolve their hostname at deploy time.
		if ep.Hostname != "" || ep.Provider == "private_tailscale_https" {
			return true
		}
	}
	return false
}

// disableTraefikRouting removes every traefik.* label and sets
// traefik.enable=false, keeping Clank's management labels.
func disableTraefikRouting(labels map[string]string) {
	for k := range labels {
		if strings.HasPrefix(k, "traefik.") {
			delete(labels, k)
		}
	}
	labels["traefik.enable"] = "false"
}

// controlEnvBool reads a boolean internal __CLANK_* control key.
func controlEnvBool(rawEnv map[string]string, key string) bool {
	v, ok := rawEnv[key]
	if !ok {
		return false
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	return err == nil && b
}
