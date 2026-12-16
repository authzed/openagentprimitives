// Package boundedname shortens a Kubernetes name that is too long for the
// place it is being put, without letting two names collapse into one.
//
// Names here are composed: a session name plus a per-pod suffix, a parent's
// name inside its child's. An object NAME may run to 253 bytes, but most of
// what is derived from one may not: a hostname, a label value, a Job name and
// a container name are all capped at 63. Cutting the name to fit is not
// enough, because truncation is not injective: two names sharing a long prefix
// become the same string, and then one pod answers to another's hostname or
// one selector matches another's objects.
package boundedname

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// hashHexLen is how many hex characters of a hash of the FULL name Shorten
// appends. 32 bits makes a collision between two names that share their kept
// prefix negligible.
const hashHexLen = 8

// MinMax is the smallest max Shorten accepts: room for the hash, its
// separator, and at least one character of the name.
const MinMax = hashHexLen + 2

// Shorten returns name unchanged when it is at most max bytes, and otherwise
// as much of its readable prefix as fits followed by "-" and 8 hex characters
// of a hash of the whole name. The result is a pure function of (name, max),
// so the same name is shortened the same way on every call, in every process,
// across restarts.
//
// Given a name that is a DNS-1123 subdomain (which every Kubernetes object
// name is), a SHORTENED result is a DNS-1123 label: dots in the kept prefix
// become dashes, runs of dashes collapse, and the '-' a cut can leave behind
// is trimmed. That makes it valid wherever a 63-byte value is wanted (a
// hostname, a label value, a name that must itself be a label). A name that
// already fits is returned as it is, dots included.
//
// It panics when max is under MinMax: that is a caller asking for a bound no
// name can meet, and returning something longer than asked would hide it.
func Shorten(name string, max int) string {
	if len(name) <= max {
		return name
	}
	if max < MinMax {
		panic("boundedname: max is too small to hold a hash")
	}
	sum := sha256.Sum256([]byte(name))
	suffix := "-" + hex.EncodeToString(sum[:])[:hashHexLen]
	prefix := strings.ReplaceAll(name[:max-len(suffix)], ".", "-")
	for strings.Contains(prefix, "--") {
		prefix = strings.ReplaceAll(prefix, "--", "-")
	}
	return strings.TrimRight(prefix, "-") + suffix
}

// LabelValueMaxLength is the longest value a Kubernetes label may carry. Kept
// here, rather than imported from apimachinery, so this package stays a
// dependency-free leaf; TestLabelValueMaxLengthMatchesKubernetes holds the two
// together.
const LabelValueMaxLength = 63

// LabelValue returns the value to stamp, or select on, for a label that
// carries an object's name: the name itself when it fits, and its shortened
// form otherwise. Every writer AND every selector of such a label must derive
// the value through this, or the two stop matching for exactly the names that
// needed shortening.
//
// A shortened value is no longer the object's name, so it cannot be used to
// Get the object. A label whose value is read back AS a name must instead keep
// the name within the limit at its source.
func LabelValue(name string) string {
	return Shorten(name, LabelValueMaxLength)
}
