//go:build desktopvm && darwin && arm64 && cgo

package vz

import (
	"context"
	"errors"
	"fmt"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"os"
	"syscall"
)

// These adapters exist only in explicit native acceptance builds. They reuse
// the production birth/audit-token and owned-file checks without a PID fallback.
func AcceptanceSupported() error                                { _, err := newHostClock(); return err }
func AcceptanceObserveProcess(pid int) (ProcessIdentity, error) { return processIdentity(pid) }
func AcceptanceSignalProcess(id ProcessIdentity, sig syscall.Signal) error {
	return signalIdentity(id, sig)
}
func AcceptanceProcessAbsent(id ProcessIdentity) (bool, error) { return identityAbsent(id) }
func AcceptanceObservePhysical(ctx context.Context, disk, efi string) ([]ProcessIdentity, error) {
	return discoverPhysicalPaths(ctx, disk, efi)
}

// AcceptanceObserveTransport polls only the existing exact owned private RPC.
// It returns immediately even when the underlying control write is blocked.
// Pending/unavailable evidence can never qualify readiness or delay cleanup.
func (p *Provider) AcceptanceObserveTransport(o desktopvm.Ownership) TransportObservation {
	p.mu.Lock()
	pr := p.clients[o.Handle]
	p.mu.Unlock()
	if pr == nil || pr.ownership != o {
		return TransportObservation{Unavailable: true}
	}
	return pr.transport.poll(func() (TransportObservation, error) {
		var result TransportObservation
		err := pr.client.Call("Supervisor.TransportSnapshot", Empty{}, &result)
		return result, err
	})
}

// AcceptanceObserveGuestStartup filters the existing bounded serial capture;
// it cannot read arbitrary paths or export arbitrary guest output.
func (p *Provider) AcceptanceObserveGuestStartup(o desktopvm.Ownership) GuestStartupObservation {
	p.mu.Lock()
	pr := p.clients[o.Handle]
	p.mu.Unlock()
	if pr == nil || pr.ownership != o {
		return GuestStartupObservation{Unavailable: true}
	}
	return pr.guestStartup.poll(func() (GuestStartupObservation, error) { return readOwnedGuestStartup(o) })
}
func readOwnedGuestStartup(o desktopvm.Ownership) (GuestStartupObservation, error) {
	if _, err := loadDomain(o); err != nil {
		return GuestStartupObservation{}, err
	}
	f, err := openCleanupFile(o, "console.log", os.O_RDONLY)
	if err != nil {
		return GuestStartupObservation{}, err
	}
	s, err := readGuestStartupRecords(f)
	return s, errors.Join(err, f.Close())
}

// AcceptanceDomain captures all exact births only after cross-checking the
// trusted owned ledger against live identities and the exact disk/EFI pair.
type AcceptanceDomain struct{ Helper, Supervisor, Physical ProcessIdentity }

func AcceptanceObserveDomain(ctx context.Context, ownership desktopvm.Ownership) (AcceptanceDomain, error) {
	r, err := loadDomain(ownership)
	if err != nil {
		return AcceptanceDomain{}, err
	}
	if r.Helper == nil || r.Supervisor == nil || r.Physical == nil {
		return AcceptanceDomain{}, fmt.Errorf("domain birth evidence not yet complete")
	}
	for _, id := range []*ProcessIdentity{r.Helper, r.Supervisor} {
		observed, err := processIdentity(id.PID)
		if err != nil || observed != *id {
			return AcceptanceDomain{}, fmt.Errorf("domain actor birth not live or changed")
		}
	}
	ids, err := discoverPhysical(ctx, ownership)
	if err != nil {
		return AcceptanceDomain{}, err
	}
	if len(ids) != 1 || ids[0] != *r.Physical {
		return AcceptanceDomain{}, fmt.Errorf("owned physical pair does not match ledger birth")
	}
	return AcceptanceDomain{Helper: *r.Helper, Supervisor: *r.Supervisor, Physical: *r.Physical}, nil
}
