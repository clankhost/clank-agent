package docker

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// reservedVolumeNames are Docker volumes that belong to the agent or to a Clank
// control-plane stack. Mounting one into a customer container would hand it TLS
// private keys (clank-acme), every project's backups (clank-backups), the
// platform CA (clank-ca) or the platform's databases.
var reservedVolumeNames = map[string]bool{
	"clank-acme":             true,
	"clank-backups":          true,
	"clank-ca":               true,
	"avatars":                true,
	"grafana":                true,
	"grafanadata":            true,
	"loki":                   true,
	"lokidata":               true,
	"pgdata":                 true,
	"pgdata-isolated":        true,
	"postgres":               true,
	"promtaildata":           true,
	"redisdata":              true,
	"registry":               true,
	"registry-data":          true,
	"registry-data-isolated": true,
	"victoria":               true,
	"vmagentdata":            true,
	"vmdata":                 true,
}

// platformComposeProjectRe matches compose project names of Clank stacks.
var platformComposeProjectRe = regexp.MustCompile(`^clank(-[a-z0-9]+)?$`)

// reservedVolumeFamilies are volume-key prefixes used by Clank compose stacks.
// They apply to compose-scoped names ("<project>_<key>") of a Clank stack,
// e.g. clank-prod_pgdata-isolated or clank-dev_clank-ca.
var reservedVolumeFamilies = []string{
	"avatars", "clank-", "grafana", "loki", "pgdata", "postgres", "promtail",
	"redis", "registry", "victoria", "vm",
}

// ValidateVolumeName rejects volume names that are malformed or that refer to
// agent/platform-owned volumes. It must be applied to every volume a customer
// container mounts.
func ValidateVolumeName(name string) error {
	if name == "" {
		return fmt.Errorf("volume name must not be empty")
	}
	if strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("invalid volume name %q: path separators are not allowed", name)
	}
	for _, r := range name {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("invalid volume name %q: whitespace and control characters are not allowed", name)
		}
	}
	if IsReservedVolumeName(name) {
		return fmt.Errorf("volume %q is reserved for the Clank platform and cannot be mounted by a service", name)
	}
	return nil
}

// IsReservedVolumeName reports whether name is an agent or control-plane volume.
func IsReservedVolumeName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if reservedVolumeNames[lower] {
		return true
	}
	// Compose-scoped platform volumes: "<project>_<key>" where project is a
	// Clank stack name such as clank, clank-prod or clank-dev.
	if idx := strings.LastIndex(lower, "_"); idx > 0 && platformComposeProjectRe.MatchString(lower[:idx]) {
		key := lower[idx+1:]
		if reservedVolumeNames[key] {
			return true
		}
		for _, family := range reservedVolumeFamilies {
			if strings.HasPrefix(key, family) {
				return true
			}
		}
	}
	return false
}

// reservedLabelPrefixes are label namespaces that steer Traefik routing or
// Clank's own container discovery. Docker merges image LABELs into a
// container's labels, so a customer image could otherwise inject routers for
// other hostnames or masquerade as clank-traefik / clank-cloudflared.
var reservedLabelPrefixes = []string{"traefik.", "clank."}

func isReservedLabelKey(key string) bool {
	lower := strings.ToLower(key)
	for _, prefix := range reservedLabelPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// InheritedReservedLabels returns, sorted, the traefik.* and clank.* label keys
// an image carries that the container's own labels do not set. These are the
// labels Docker would otherwise silently inherit from the image.
func InheritedReservedLabels(imageLabels, containerLabels map[string]string) []string {
	var keys []string
	for k := range imageLabels {
		if !isReservedLabelKey(k) {
			continue
		}
		if _, ok := containerLabels[k]; ok {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// NeutralizeImageLabels returns a copy of containerLabels in which every
// traefik.* / clank.* label inherited from the image is overridden with an
// empty value, so only labels Clank generated carry meaning. A container that
// Clank did not explicitly enable for Traefik also gets traefik.enable=false.
// Docker gives container labels precedence over image labels, so this is
// enough to stop an image LABEL from creating routers or middlewares.
func NeutralizeImageLabels(imageLabels, containerLabels map[string]string) (map[string]string, []string) {
	out := make(map[string]string, len(containerLabels)+len(imageLabels)+1)
	for k, v := range containerLabels {
		out[k] = v
	}
	neutralized := InheritedReservedLabels(imageLabels, containerLabels)
	for _, k := range neutralized {
		out[k] = ""
	}
	if _, ok := containerLabels["traefik.enable"]; !ok {
		out["traefik.enable"] = "false"
	}
	return out, neutralized
}
