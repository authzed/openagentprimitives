package podspec

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// hostnameHashHexLen is how many hex characters of a hash of the FULL pod name
// HostnameFor appends when it shortens one. Truncation alone is not injective:
// two pods whose names share a long prefix would get the same hostname. 32
// bits makes that collision negligible.
const hostnameHashHexLen = 8

// HostnameFor returns the spec.hostname to set on a pod named podName, or ""
// when the pod name already serves.
//
// A pod may be NAMED with up to 253 bytes, but a hostname is a single DNS
// label of at most 63. Left unset, the kubelet derives the hostname from the
// pod name and silently truncates it to 63, so a long-named pod boots with a
// hostname that is no longer its own name. Pod names here are composed from a
// session name plus per-pod suffixes, and a delegated child's session name
// already embeds its parent's, so a sidecar or sandbox pod crosses that limit
// with quite ordinary names. A workload that derives an identity from its
// hostname (prefixing it, registering it with another system) then builds a
// name that system refuses.
//
// A name that fits returns "", so every pod that already had a usable hostname
// is built exactly as before. A longer one keeps as much of its readable
// prefix as fits, then a hash of the whole name; dots become dashes because a
// pod name is a subdomain and a hostname is not, and the trailing '-' a cut
// can leave is trimmed so the result stays a valid DNS-1123 label.
func HostnameFor(podName string) string {
	if len(podName) <= validation.DNS1123LabelMaxLength {
		return ""
	}
	sum := sha256.Sum256([]byte(podName))
	suffix := "-" + hex.EncodeToString(sum[:])[:hostnameHashHexLen]
	keep := validation.DNS1123LabelMaxLength - len(suffix)
	prefix := strings.ReplaceAll(podName[:keep], ".", "-")
	for strings.Contains(prefix, "--") {
		prefix = strings.ReplaceAll(prefix, "--", "-")
	}
	return strings.TrimRight(prefix, "-") + suffix
}
