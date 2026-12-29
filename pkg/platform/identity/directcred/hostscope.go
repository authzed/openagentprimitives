package directcred

import (
	"fmt"
	"net/netip"

	"golang.org/x/net/publicsuffix"
)

// CheckLoginHost reports whether an already-canonical host (see
// browserpolicy.CanonicalHost) is narrow enough to be a login's host. Every
// Source runs its hosts through it, so the backends agree on what a login may
// name.
//
// A login's hosts can widen the browser egress allowlist (a toolbox with
// identitySites set), and whoever can edit one vault item or one login Secret
// key picks them. A public suffix -- "com", "co.uk", "github.io", or an
// unlisted single label such as "localhost" -- would become a suffix match
// for every site under it, and an IP literal is not a site at all, so both are
// refused. The public-suffix list is the bound rather than a label count,
// because "co.uk" has two labels and is still a whole registry.
func CheckLoginHost(canonical string) error {
	if _, err := netip.ParseAddr(canonical); err == nil {
		return fmt.Errorf("directcred: login host %q is an IP address, not a site", canonical)
	}
	if _, err := publicsuffix.EffectiveTLDPlusOne(canonical); err != nil {
		return fmt.Errorf("directcred: login host %q is a public suffix, which would match every site under it", canonical)
	}
	return nil
}
