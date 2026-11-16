//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"fmt"
	"strings"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
)

// This fixed-size allowlist deliberately excludes journal identity, ownership,
// grants and guest output. A rejecting observation survives all later cleanup.
type adminStopHostObservation struct {
	ObservedAt                         string
	Phase                              host.Phase
	Revoked                            bool
	Generation                         uint64
	ObservationFailed                  bool
	Error                              string
	RevokedAt, TerminatedAt, CleanedAt string
	Rejection                          adminStopPreActionRejection
}

type adminStopPreActionRejection struct {
	Revoked, Gone, Failed, Error, ObservationFailed bool
}

func (r adminStopPreActionRejection) rejected() bool {
	return r.Revoked || r.Gone || r.Failed || r.Error || r.ObservationFailed
}

// pollAdminStopPreAction retains the existing pending/binding contract, then
// durably checkpoints the validated host observation BEFORE returning the
// original guard error or permitting the marker/birth/action gates to proceed.
func pollAdminStopPreAction(support string, tc *api.ToolCall, e *adminStopEvidence, persist func() error, now func() time.Time) (host.Record, bool, error) {
	r, ready, err := pollInvocationRecord(support, tc)
	if err != nil || !ready {
		return host.Record{}, false, err
	}
	st := r.State
	rejection := adminStopPreActionRejection{
		Revoked: st.Revoked, Gone: st.Phase == host.Gone, Failed: st.Phase == host.Failed,
		Error: st.Error != "", ObservationFailed: st.ObservationFailed,
	}
	if e.PreActionHost == nil || !e.PreActionHost.Rejection.rejected() {
		phase := st.Phase
		switch phase {
		case host.Reserved, host.Starting, host.Ready, host.Revoked, host.Stopping, host.Terminated, host.CleanupPending, host.Gone, host.Failed:
		default:
			phase = "unknown"
		}
		// Known opaque secrets need masking even without a credential label.
		diagnostic := st.Error
		for _, private := range []string{r.Ownership.Token, strings.TrimSpace(tc.Spec.Stdin)} {
			if private != "" {
				diagnostic = strings.ReplaceAll(diagnostic, private, "[REDACTED]")
			}
		}
		e.PreActionHost = &adminStopHostObservation{
			ObservedAt: adminStopObservationTime(now()), Phase: phase,
			Revoked: st.Revoked, Generation: st.Generation, ObservationFailed: st.ObservationFailed,
			Error:        invocationDiagnostic(diagnostic, 256),
			RevokedAt:    adminStopObservationTime(st.RevokedAt),
			TerminatedAt: adminStopObservationTime(st.TerminatedAt), CleanedAt: adminStopObservationTime(st.CleanedAt),
			Rejection: rejection,
		}
	}
	if err := persist(); err != nil {
		return host.Record{}, false, fmt.Errorf("persist pre-action host diagnostics: %w", err)
	}
	if rejection.rejected() {
		return host.Record{}, false, fmt.Errorf("invocation ended before selected stop")
	}
	return r, true, nil
}

// Match existing report timestamps: optional UTC RFC3339Nano strings. Invalid
// journal dates get a fixed sentinel rather than an unbounded/unparseable date.
func adminStopObservationTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	t = t.UTC()
	if t.Year() < 0 || t.Year() > 9999 {
		return "invalid"
	}
	return t.Format(time.RFC3339Nano)
}
