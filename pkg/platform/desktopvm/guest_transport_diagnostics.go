package desktopvm

// GuestTransportDirection is a payload-free observation of returned stream IO.
// Error is fixed: 0 unknown, 1 OK, 2 timeout, 3 closed, 4 canceled, 5 IO.
type GuestTransportDirection struct {
	Bytes                              uint64
	StartedUnixNano, CompletedUnixNano int64
	Error                              uint8
}

// GuestTransportDiagnostics is passive cached evidence, never readiness or
// authority. A zero worker timestamp leaves sample time unknown and stale.
type GuestTransportDiagnostics struct {
	Pending, Unavailable, Stale, SampleTimeKnown bool
	SampledUnixNano, AgeNanos                    int64
	ConnectAttempts                              uint64
	ConnectedUnixNano                            int64
	ConnectError, FDConversion                   uint8
	ToGuest, FromGuest                           GuestTransportDirection
}
