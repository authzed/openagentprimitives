package v1alpha1

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
)

// AgentClassDocsMaxLength mirrors the MaxLength marker on AgentClassSpec.Docs.
const AgentClassDocsMaxLength = 2048

// AgentClassDocsPattern mirrors the Pattern marker on AgentClassSpec.Docs.
// A kubebuilder marker cannot reference a constant, so the two are written
// twice; TestAgentClassDocs_PatternMatchesCRD fails if they differ.
const AgentClassDocsPattern = `^https://([A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?\.)+[A-Za-z]([A-Za-z0-9-]*[A-Za-z0-9])?(:([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5]))?(/([A-Za-z0-9._~!$&'()*+,;=:@/-]|%[0-9A-Fa-f]{2})*)?(#([A-Za-z0-9._~!$&'()*+,;=:@/-]|%[0-9A-Fa-f]{2})*)?$`

var agentClassDocsRE = regexp.MustCompile(AgentClassDocsPattern)

// ValidateAgentClassDocs reports whether raw is an acceptable
// AgentClass.spec.docs link: one that is safe to hand a user to follow as a
// plain GET. It must be https, name a dotted DNS hostname, and carry neither a
// query string nor a user:password@ portion; a path and a #fragment are
// allowed.
//
// The host rule is about how the host is WRITTEN, not where it resolves. It
// refuses IP-address literals ("10.0.0.1", "[::1]") and bare single-label
// names ("localhost"). It does not, and cannot, refuse a dotted name that
// resolves to a private or loopback address: "docs.corp.internal",
// "x.svc.cluster.local" and "127.0.0.1.nip.io" all pass. That is deliberate:
// internal documentation sites are a legitimate target, and nothing in the
// platform fetches this link server-side — it is only shown to a person (the
// Slack Home tab, oap agent show) or repeated as text by the agent. Anything
// that ever does fetch it must apply its own egress controls rather than
// trust this check.
//
// Path and fragment are a positive list of printable ASCII rather than a list
// of exclusions: the link is repeated verbatim in the agent's system prompt,
// and "everything but ? and whitespace" let through line separators and
// direction overrides that are not whitespace to a regexp but are to a reader.
//
// Admission already applies the same pattern. Every reader calls this anyway
// and renders nothing on an error, so a value that reached storage some other
// way never becomes a link.
func ValidateAgentClassDocs(raw string) error {
	if len(raw) > AgentClassDocsMaxLength {
		return fmt.Errorf("docs link is %d characters; the limit is %d", len(raw), AgentClassDocsMaxLength)
	}
	if !agentClassDocsRE.MatchString(raw) {
		return errors.New("docs link must be an https URL with a DNS hostname and no query string or credentials; characters outside the plain URL set must be percent-encoded")
	}
	// The pattern decides; the parse is a second, independent reading of the
	// same string, so a hole in one is not a hole in both.
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("docs link does not parse as a URL: %w", err)
	}
	switch {
	case u.Scheme != "https":
		return errors.New("docs link must use https")
	case u.User != nil:
		return errors.New("docs link must not carry credentials")
	case u.RawQuery != "" || u.ForceQuery:
		return errors.New("docs link must not carry a query string")
	case u.Hostname() == "":
		return errors.New("docs link must name a host")
	}
	return nil
}

// DocsURL returns the class's documentation link: "" when none is set, the
// link when it is valid, and an error when a value is set but unacceptable.
// Callers render nothing on an error and log it.
func (s *AgentClassSpec) DocsURL() (string, error) {
	if s.Docs == "" {
		return "", nil
	}
	if err := ValidateAgentClassDocs(s.Docs); err != nil {
		return "", err
	}
	return s.Docs, nil
}
