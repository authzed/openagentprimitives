//go:build darwin && arm64 && cgo

package vz

import (
	"time"

	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
)

// ObserveGuestTransport returns cached payload-free evidence without waiting
// for the existing owned RPC. It does not establish readiness or authority.
func (p *Provider) ObserveGuestTransport(o desktopvm.Ownership) desktopvm.GuestTransportDiagnostics {
	return projectGuestTransport(p.observeTransport(o), time.Now())
}

func (p *Provider) observeTransport(o desktopvm.Ownership) TransportObservation {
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

func projectGuestTransport(observation TransportObservation, now time.Time) desktopvm.GuestTransportDiagnostics {
	s := observation.Snapshot
	known := s.SampledUnixNano > 0
	age := int64(0)
	if known {
		age = max(now.UnixNano()-s.SampledUnixNano, 0)
	}
	return desktopvm.GuestTransportDiagnostics{
		Pending: observation.Pending, Unavailable: observation.Unavailable,
		SampleTimeKnown: known, SampledUnixNano: s.SampledUnixNano, AgeNanos: age,
		Stale:           !known || s.SampledUnixNano > now.UnixNano() || age > int64(2*time.Second),
		ConnectAttempts: s.ConnectAttempts, ConnectedUnixNano: s.ConnectedUnixNano,
		ConnectError: uint8(s.ConnectError), FDConversion: uint8(s.FDConversion),
		ToGuest: projectGuestTransportDirection(s.ToGuest), FromGuest: projectGuestTransportDirection(s.FromGuest),
	}
}

func projectGuestTransportDirection(d TransportDirection) desktopvm.GuestTransportDirection {
	return desktopvm.GuestTransportDirection{
		Bytes: d.Bytes, StartedUnixNano: d.StartedUnixNano,
		CompletedUnixNano: d.CompletedUnixNano, Error: uint8(d.Error),
	}
}
