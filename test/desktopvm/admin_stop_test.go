//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"context"
	"errors"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestAdminStopFixtureUsesFixedNoncooperativeWorkload(t *testing.T) {
	f := newAdminStopFixture("sha256:"+strings.Repeat("a", 64), strings.Repeat("b", 64))
	nonce := strings.Repeat("c", 64)
	tc := newAdminStopCall(f, metav1.OwnerReference{}, 0, nonce)
	require.Equal(t, api.ToolCallModeSync, tc.Spec.Mode)
	require.Equal(t, 480*time.Second, tc.Spec.Timeout.Duration)
	require.Equal(t, nonce+"\n", tc.Spec.Stdin)
	require.Empty(t, tc.Spec.CaptureOutputs)
	require.Empty(t, tc.Spec.InputArtifacts)
	command := f.class.Spec.Tools[0].Command[2]
	for _, part := range []string{"trap '' TERM INT HUP", "test -c /dev/hvc0", "test -w /dev/hvc0", "10000", "IFS= read -r nonce", "while :", "AP_ACCEPTANCE_LOOP:%s"} {
		require.Contains(t, command, part)
	}
	require.NotContains(t, command, nonce)
	require.Equal(t, 1, strings.Count(command, "> /dev/hvc0"))
}

func TestAdminStopConsoleMarkerIsBoundedAndOwned(t *testing.T) {
	support := t.TempDir()
	dir := filepath.Join(support, "execution-journal-guests", strings.Repeat("a", 64))
	require.NoError(t, os.MkdirAll(dir, 0700))
	path := filepath.Join(dir, "console.log")
	nonce := strings.Repeat("b", 64)
	for _, tt := range []struct {
		name, text string
		want       bool
		bad        bool
	}{
		{"valid", "boot\nAP_ACCEPTANCE_LOOP:" + nonce + "\n", true, false},
		{"tty crlf", "boot\r\nAP_ACCEPTANCE_LOOP:" + nonce + "\r\n", true, false},
		{"partial", "AP_ACCEPTANCE_LOOP:" + nonce, false, false},
		{"stale", "AP_ACCEPTANCE_LOOP:" + strings.Repeat("c", 64) + "\n", false, false},
		{"not line", "prefixAP_ACCEPTANCE_LOOP:" + nonce + "\n", false, false},
		{"duplicate", "AP_ACCEPTANCE_LOOP:" + nonce + "\nAP_ACCEPTANCE_LOOP:" + nonce + "\n", false, true},
		{"full", strings.Repeat("x", 64<<10), false, true},
		{"oversize", strings.Repeat("x", (64<<10)+1), false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, []byte(tt.text), 0600))
			got, n, err := readAdminStopMarker(support, dir, nonce)
			if tt.bad {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.want, got)
			require.LessOrEqual(t, n, 64<<10)
		})
	}
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink("/dev/null", path))
	_, _, err := readAdminStopMarker(support, dir, nonce)
	require.Error(t, err)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Mkdir(path, 0700))
	_, _, err = readAdminStopMarker(support, dir, nonce)
	require.Error(t, err)
	_, _, err = readAdminStopMarker(support, filepath.Dir(dir), nonce)
	require.Error(t, err)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Remove(dir))
	other := t.TempDir()
	require.NoError(t, os.Symlink(other, dir))
	_, _, err = readAdminStopMarker(support, dir, nonce)
	require.Error(t, err)
}

func TestAdminStopMeasuresAbsenceBeforeCLICompletes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started := make(chan struct{})
	base := time.Now()
	checks := 0
	e := adminStopEvidence{MarkerObservedAt: "known", BirthsCaptured: true}
	ops := adminStopOperations{now: func() time.Time { return base }, pause: pauseAdminObservation, revalidate: allowStopRevalidation,
		start: func(ctx context.Context, boundary func() error) (func() adminStopCommandResult, error) {
			if err := boundary(); err != nil {
				return nil, err
			}
			close(started)
			return func() adminStopCommandResult {
				<-ctx.Done()
				return adminStopCommandResult{finishedAt: base.Add(time.Second), err: ctx.Err()}
			}, nil
		}, absent: func() (bool, error) {
			checks++
			if checks == 1 {
				return false, nil
			}
			<-started
			return true, nil
		}}
	observed := false
	err := performAdminStop(ctx, &e, ops, func() error {
		if e.PhysicalAbsentAt != "" {
			observed = true
			cancel()
		}
		return nil
	})
	require.Error(t, err)
	require.True(t, observed)
	require.Equal(t, int64(0), e.PhysicalAbsentElapsedNs)
	require.NotEmpty(t, e.CLIReturnedAt)
	require.NotEmpty(t, e.ActionError)
}

func TestAdminStopTimingAndPrerequisiteFailures(t *testing.T) {
	for _, tt := range []struct {
		name               string
		births, marker     bool
		delay              time.Duration
		observeErr, runErr error
		wantError          bool
	}{
		{name: "timely", births: true, marker: true, delay: 15 * time.Second},
		{name: "late", births: true, marker: true, delay: 15*time.Second + 1, wantError: true},
		{name: "no marker", births: true, wantError: true}, {name: "no births", marker: true, wantError: true},
		{name: "uncertain", births: true, marker: true, observeErr: errors.New("uncertain"), wantError: true},
		{name: "CLI failure", births: true, marker: true, runErr: errors.New("CLI failure"), wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := time.Now()
			now := base
			checks := 0
			e := adminStopEvidence{BirthsCaptured: tt.births}
			if tt.marker {
				e.MarkerObservedAt = "known"
			}
			ops := adminStopOperations{now: func() time.Time { return now }, pause: pauseAdminObservation, revalidate: allowStopRevalidation,
				start: fakeAdminStopStart(adminStopCommandResult{finishedAt: base, err: tt.runErr}),
				absent: func() (bool, error) {
					checks++
					if checks == 1 {
						return false, nil
					}
					now = base.Add(tt.delay)
					return true, tt.observeErr
				}}
			err := performAdminStop(context.Background(), &e, ops, func() error { return nil })
			if tt.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.True(t, e.CLICompleted)
				require.Equal(t, tt.delay.Nanoseconds(), e.PhysicalAbsentElapsedNs)
			}
			if !tt.marker || !tt.births {
				require.Zero(t, checks)
			}
		})
	}
}

func TestAdminStopTerminalAndRefusalAreNarrow(t *testing.T) {
	for _, reason := range []string{"ExecClosed", "InvocationStopped", "NonZeroExit", "Timeout", "SandboxUnresolved"} {
		tc := &api.ToolCall{Status: api.ToolCallStatus{Conditions: []metav1.Condition{{Type: api.ToolCallConditionFailed, Status: metav1.ConditionTrue, Reason: reason}}}}
		err := validateAdminStopTerminal(tc, "attempt", "bound", "https://192.168.64.9:5053")
		require.Error(t, err, "a reason alone is never stop proof")
	}
	endpoint := "https://192.168.64.9:5053"
	tc := &api.ToolCall{Status: api.ToolCallStatus{Execution: &api.InvocationExecutionStatus{SandboxKind: "desktop-vm", AttemptID: "attempt", DispatchState: "pending"}, Conditions: []metav1.Condition{
		{Type: api.ToolCallConditionValidated, Status: metav1.ConditionTrue},
		{Type: api.ToolCallConditionFailed, Status: metav1.ConditionTrue, Reason: api.ReasonSandboxUnresolved},
	}}}
	for _, tt := range []struct {
		message string
		valid   bool
	}{
		{"Desktop bridge: unknown recovery denied by local stop", true},
		{`Post "https://192.168.64.9:5053/recover": dial tcp 192.168.64.9:5053: connect: connection refused`, false},
		{`Post "https://192.168.64.9:5053/recover": dial tcp 192.168.64.9:5053: connect: no route to host`, false},
		{`Post "https://192.168.64.9:5053/recover": context deadline exceeded`, false},
		{`Post "https://192.168.64.8:5053/recover": context deadline exceeded`, false},
		{`Post "https://192.168.64.9:5053/ensure": context deadline exceeded`, false},
		{`Post "https://192.168.64.9:5053/recover": x509: unknown authority`, false},
		{"context deadline exceeded", false}, {"Desktop bridge unavailable", false},
	} {
		tc.Status.Conditions[1].Message = tt.message
		err := validateAdminStopRefusal(tc, endpoint)
		if tt.valid {
			require.NoError(t, err)
		} else {
			require.Error(t, err)
		}
	}
	tc.Status.Conditions[1].Message = `Post "https://192.168.64.9:5053/recover": context deadline exceeded`
	tc.Status.Conditions[0].Status = metav1.ConditionFalse
	require.Error(t, validateAdminStopRefusal(tc, endpoint))
}

func TestAdminStopTrustAndInventoryRequirePositiveEvidence(t *testing.T) {
	support := t.TempDir()
	require.NoError(t, os.Chmod(support, 0700))
	require.NoError(t, os.Mkdir(filepath.Join(support, "execution-trust"), 0700))
	path := filepath.Join(support, "execution-trust", "trust.json")
	for _, data := range []string{`{}`, `{"Disabled":false,"Installation":"owned","Phase":"ready"}`, `{"Disabled":true,"Installation":"foreign","Phase":"ready"}`} {
		require.NoError(t, os.WriteFile(path, []byte(data), 0600))
		require.Error(t, readAdminStopDisabled(support, "owned"))
	}
	require.NoError(t, os.WriteFile(path, []byte(`{"Disabled":true,"Installation":"owned","Phase":"ready","SigningSeed":"NEVER PRINT"}`), 0600))
	require.NoError(t, readAdminStopDisabled(support, "owned"))
	handle := strings.Repeat("a", 64)
	require.NoError(t, os.Mkdir(filepath.Join(support, "execution-journal"), 0700))
	require.NoError(t, os.Mkdir(filepath.Join(support, "execution-journal-guests"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(support, "execution-journal", handle+".json"), []byte("{}"), 0600))
	require.NoError(t, checkAdminStopInventory(support, host.Handle(handle)))
	require.NoError(t, os.Mkdir(filepath.Join(support, "execution-journal-guests", "unexpected"), 0700))
	require.Error(t, checkAdminStopInventory(support, host.Handle(handle)))
	require.NoError(t, os.Remove(filepath.Join(support, "execution-journal-guests", "unexpected")))
	require.NoError(t, os.WriteFile(filepath.Join(support, "execution-journal", strings.Repeat("b", 64)+".json"), []byte("{}"), 0600))
	require.Error(t, checkAdminStopInventory(support, host.Handle(handle)))
}

func TestAdminStopPrivateCommandUsesOnlyOwnedPathAndRedacts(t *testing.T) {
	support := "/private/tmp/synthetic-owned/support"
	boundaryReached := false
	_, err := startPrivateAdminStop(context.Background(), "/private/tmp/signed-oap", support, []string{"PATH=/usr/bin:/bin"}, func(cmd *exec.Cmd) error {
		require.True(t, boundaryReached)
		require.Equal(t, []string{"/private/tmp/signed-oap", "desktop", "--support-dir", support, "execution", "stop"}, cmd.Args)
		require.Equal(t, []string{"PATH=/usr/bin:/bin"}, cmd.Env)
		_, err := io.WriteString(cmd.Stderr, "token=never-display\nowned stop failed\n")
		require.NoError(t, err)
		return errors.New("https://fixture.invalid/?signature=never-display")
	}, time.Now, func() error { boundaryReached = true; return nil })
	require.Error(t, err)
	require.NotContains(t, err.Error(), "never-display")
	require.Contains(t, err.Error(), "owned stop failed")
}

func TestAdminStopFailureCancelsAndJoinsCommand(t *testing.T) {
	for _, phase := range []string{"initial persist", "observer", "absence persist"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			started := false
			joined := make(chan struct{})
			checks := 0
			e := adminStopEvidence{BirthsCaptured: true, MarkerObservedAt: "known"}
			ops := adminStopOperations{now: time.Now, pause: pauseAdminObservation, revalidate: allowStopRevalidation,
				start: func(ctx context.Context, boundary func() error) (func() adminStopCommandResult, error) {
					if err := boundary(); err != nil {
						return nil, err
					}
					started = true
					return func() adminStopCommandResult {
						<-ctx.Done()
						close(joined)
						return adminStopCommandResult{finishedAt: time.Now(), err: ctx.Err()}
					}, nil
				},
				absent: func() (bool, error) {
					checks++
					if checks == 1 {
						return false, nil
					}
					if phase == "observer" {
						return false, errors.New("uncertain")
					}
					return true, nil
				}}
			err := performAdminStop(ctx, &e, ops, func() error {
				if phase == "initial persist" || (phase == "absence persist" && e.PhysicalAbsentAt != "") {
					return errors.New("persist failed")
				}
				return nil
			})
			require.Error(t, err)
			if phase == "initial persist" {
				require.False(t, started)
			} else {
				select {
				case <-joined:
				default:
					t.Fatal("command not joined")
				}
				require.NotEmpty(t, e.CLIReturnedAt)
				require.NotEmpty(t, e.CLIError)
			}
			require.NotEmpty(t, e.ActionError)
		})
	}
}

func TestAdminStopConsoleRejectsPublicOwnedDirectory(t *testing.T) {
	support := t.TempDir()
	dir := filepath.Join(support, "execution-journal-guests", strings.Repeat("a", 64))
	require.NoError(t, os.MkdirAll(dir, 0700))
	nonce := strings.Repeat("b", 64)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "console.log"), []byte("AP_ACCEPTANCE_LOOP:"+nonce+"\n"), 0600))
	require.NoError(t, os.Chmod(dir, 0755))
	_, _, err := readAdminStopMarker(support, dir, nonce)
	require.Error(t, err)
}

func TestAdminStopGuestCommandHasOwnLineAndParses(t *testing.T) {
	require.Contains(t, adminStopCommand, `printf '\nAP_ACCEPTANCE_LOOP:%s\n'`)
	command := exec.Command("/bin/sh", "-n", "-c", adminStopCommand)
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
}

func TestAdminStopRejectsPhysicalAbsenceBeforeAction(t *testing.T) {
	called := false
	e := adminStopEvidence{BirthsCaptured: true, MarkerObservedAt: "known"}
	ops := adminStopOperations{now: time.Now, pause: pauseAdminObservation, revalidate: allowStopRevalidation,
		start: func(_ context.Context, boundary func() error) (func() adminStopCommandResult, error) {
			if err := boundary(); err != nil {
				return nil, err
			}
			called = true
			return func() adminStopCommandResult { return adminStopCommandResult{finishedAt: time.Now()} }, nil
		},
		absent: func() (bool, error) { return true, nil }}
	err := performAdminStop(context.Background(), &e, ops, func() error { return nil })
	require.Error(t, err)
	require.False(t, called)
	require.Empty(t, e.RequestedAt)
	require.False(t, e.CLILaunched)
}

func TestAdminStopRetainsCLIResultAfterObservationFailure(t *testing.T) {
	base := time.Now()
	returned := make(chan struct{})
	checks := 0
	e := adminStopEvidence{BirthsCaptured: true, MarkerObservedAt: "known"}
	sentinel := errors.New("observer failed after command completed")
	writeErr := errors.New("final persistence failed")
	ops := adminStopOperations{now: func() time.Time { return base }, pause: pauseAdminObservation, revalidate: allowStopRevalidation,
		start: func(_ context.Context, boundary func() error) (func() adminStopCommandResult, error) {
			if err := boundary(); err != nil {
				return nil, err
			}
			return func() adminStopCommandResult {
				close(returned)
				return adminStopCommandResult{finishedAt: base.Add(time.Second)}
			}, nil
		},
		absent: func() (bool, error) {
			checks++
			if checks == 1 {
				return false, nil
			}
			<-returned
			return false, sentinel
		}}
	err := performAdminStop(context.Background(), &e, ops, func() error {
		if e.ActionError != "" {
			return writeErr
		}
		return nil
	})
	require.ErrorIs(t, err, sentinel)
	require.ErrorIs(t, err, writeErr)
	require.True(t, e.CLICompleted)
	require.Equal(t, base.Add(time.Second).UTC().Format(time.RFC3339Nano), e.CLIReturnedAt)
	require.Equal(t, int64(time.Second), e.CLIReturnedElapsedNs)
	require.Contains(t, e.ActionError, sentinel.Error())
}

func allowStopRevalidation(context.Context) error { return nil }
func fakeAdminStopStart(result adminStopCommandResult) func(context.Context, func() error) (func() adminStopCommandResult, error) {
	return func(_ context.Context, boundary func() error) (func() adminStopCommandResult, error) {
		if err := boundary(); err != nil {
			return nil, err
		}
		return func() adminStopCommandResult { return result }, nil
	}
}

func TestAdminStopLaunchRejectsEarlierStopRecords(t *testing.T) {
	base := time.Now()
	original := host.Record{State: host.State{Phase: host.Ready, Generation: 1}}
	for _, cause := range []string{"revoked", "revoked timestamp", "terminated", "cleaned", "failed", "generation", "controller stop"} {
		t.Run(cause, func(t *testing.T) {
			current := original
			tc := &api.ToolCall{Status: api.ToolCallStatus{Execution: &api.InvocationExecutionStatus{}}}
			e := adminStopEvidence{BirthsCaptured: true, MarkerObservedAt: "known"}
			launched := false
			now := base
			ops := adminStopOperations{now: func() time.Time { return now }, pause: pauseAdminObservation,
				revalidate: func(context.Context) error { return validateAdminStopLaunch(original, current, tc) },
				start: func(_ context.Context, boundary func() error) (func() adminStopCommandResult, error) {
					if err := boundary(); err != nil {
						return nil, err
					}
					launched = true
					return func() adminStopCommandResult { return adminStopCommandResult{finishedAt: now} }, nil
				},
				absent: func() (bool, error) { return false, nil }}
			err := performAdminStop(context.Background(), &e, ops, func() error {
				// The old marker snapshot was live; stop occurs DURING preparation persistence.
				now = base.Add(time.Second)
				switch cause {
				case "revoked":
					current.State.Revoked = true
				case "revoked timestamp":
					current.State.RevokedAt = base
				case "terminated":
					current.State.TerminatedAt = base
				case "cleaned":
					current.State.CleanedAt = base
				case "failed":
					current.State.Phase = host.Failed
				case "generation":
					current.State.Generation++
				case "controller stop":
					stamp := metav1.NewTime(base)
					tc.Status.Execution.StopRequestedAt = &stamp
				}
				return nil
			})
			require.Error(t, err)
			require.False(t, launched)
			require.Empty(t, e.RequestedAt)
			require.NotEmpty(t, e.ActionError)
		})
	}
}

func TestAdminStopChronologyRejectsPreActionSuccessfulStop(t *testing.T) {
	start := time.Now()
	original := host.Record{State: host.State{Phase: host.Ready, Generation: 1}}
	good := host.Record{State: host.State{Phase: host.Gone, Revoked: true, Generation: 2, RevokedAt: start.Add(time.Second), TerminatedAt: start.Add(2 * time.Second), CleanedAt: start.Add(3 * time.Second)}}
	require.NoError(t, validateAdminStopChronology(start, original, good))
	for _, which := range []string{"revoke", "termination", "both"} {
		t.Run(which, func(t *testing.T) {
			observed := good
			if which != "termination" {
				observed.State.RevokedAt = start.Add(-2 * time.Second)
			}
			if which != "revoke" {
				observed.State.TerminatedAt = start.Add(-time.Second)
			}
			// Successful idempotent CLI after an earlier termination cannot repair chronology.
			require.Error(t, validateAdminStopChronology(start, original, observed))
		})
	}
}

func TestAdminStopCompletionClockTruth(t *testing.T) {
	for _, tt := range []struct {
		name            string
		finish, absence time.Duration
		observeErr      error
		wantErr         bool
	}{
		{name: "CLI before absence", finish: time.Second, absence: 5 * time.Second},
		{name: "CLI after absence", finish: 8 * time.Second, absence: 5 * time.Second},
		{name: "deadline after completed CLI", finish: time.Second, absence: 16 * time.Second, wantErr: true},
		{name: "observer after completed CLI", finish: time.Second, absence: 5 * time.Second, observeErr: errors.New("uncertain identity"), wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			base := time.Now()
			var elapsed atomic.Int64
			checks := 0
			finished := make(chan struct{})
			allowFinish := make(chan struct{})
			released := false
			now := func() time.Time { return base.Add(time.Duration(elapsed.Load())) }
			e := adminStopEvidence{BirthsCaptured: true, MarkerObservedAt: "known"}
			ops := adminStopOperations{now: now, pause: pauseAdminObservation, revalidate: allowStopRevalidation,
				start: func(ctx context.Context, boundary func() error) (func() adminStopCommandResult, error) {
					if err := boundary(); err != nil {
						return nil, err
					}
					return func() adminStopCommandResult {
						if tt.finish > tt.absence {
							select {
							case <-allowFinish:
							case <-ctx.Done():
								return adminStopCommandResult{finishedAt: now(), err: ctx.Err()}
							}
						}
						elapsed.Store((2*time.Second + tt.finish).Nanoseconds())
						completion := now()
						close(finished)
						return adminStopCommandResult{finishedAt: completion}
					}, nil
				},
				absent: func() (bool, error) {
					checks++
					if checks == 1 {
						return false, nil
					}
					if tt.finish <= tt.absence {
						select {
						case <-finished:
						case <-ctx.Done():
							return false, ctx.Err()
						}
					}
					elapsed.Store((2*time.Second + tt.absence).Nanoseconds())
					return true, tt.observeErr
				}}
			snapshots := []adminStopEvidence{}
			err := performAdminStop(ctx, &e, ops, func() error {
				snapshots = append(snapshots, e)
				if e.RequestedAt == "" {
					elapsed.Store((2 * time.Second).Nanoseconds())
				}
				if e.PhysicalAbsentAt != "" && !released {
					released = true
					close(allowFinish)
				}
				return nil
			})
			if tt.wantErr {
				require.Error(t, err)
				require.NotEmpty(t, e.ActionError)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, base.Add(2*time.Second).UTC().Format(time.RFC3339Nano), e.RequestedAt, "preparation persistence is outside launch clock")
			require.Equal(t, tt.finish.Nanoseconds(), e.CLIReturnedElapsedNs)
			require.Equal(t, base.Add(2*time.Second+tt.finish).UTC().Format(time.RFC3339Nano), e.CLIReturnedAt)
			require.True(t, e.CLICompleted)
			require.Equal(t, e.CLIReturnedAt, snapshots[len(snapshots)-1].CLIReturnedAt)
			require.False(t, e.ExclusiveActionCauseProven)
			require.Contains(t, e.ActionCausalityLimitation, "No action correlation ID")
		})
	}
}

// The retained native run used synchronous execution: ExecClosed describes
// Running=False, while the transport error is Failed=NonZeroExit.
func adminStopSyncLocalStop() *api.ToolCall {
	exit := int32(-1)
	finished := metav1.NewTime(time.Unix(123, 0)) // Deliberately unrelated control clock.
	return &api.ToolCall{Spec: api.ToolCallSpec{Mode: api.ToolCallModeSync}, Status: api.ToolCallStatus{ExitCode: &exit, FinishedAt: &finished, Execution: &api.InvocationExecutionStatus{AttemptID: "attempt", SandboxKind: "desktop-vm", Sandbox: &api.SandboxHandle{Kind: "desktop-vm", Ref: "bound"}, DispatchState: "completed"}, Conditions: []metav1.Condition{
		{Type: api.ToolCallConditionValidated, Status: metav1.ConditionTrue},
		{Type: api.ToolCallConditionRunning, Status: metav1.ConditionFalse, Reason: api.ReasonExecClosed},
		{Type: api.ToolCallConditionFailed, Status: metav1.ConditionTrue, Reason: api.ReasonNonZeroExit, Message: "dispatch may already have executed; outcome indeterminate\nDesktop bridge: execution disabled by local stop"},
	}}}
}
func TestAdminStopActualSyncLocalStopForms(t *testing.T) {
	for _, message := range []string{
		"dispatch may already have executed; outcome indeterminate\nDesktop bridge: execution disabled by local stop",
		`dispatch may already have executed; outcome indeterminate` + "\n" + `Post "https://192.168.64.9:5053/exec": Desktop bridge: execution disabled by local stop`,
	} {
		c := adminStopSyncLocalStop()
		c.Status.Conditions[2].Message = message
		require.NoError(t, validateAdminStopTerminal(c, "attempt", "bound", "https://192.168.64.9:5053"))
	}
}

func TestAdminStopSyncLocalStopRejectsOtherOutcomes(t *testing.T) {
	cases := map[string]func(*api.ToolCall){
		"normal nonzero":   func(c *api.ToolCall) { *c.Status.ExitCode = 7; c.Status.Conditions[2].Message = "exit code 7" },
		"positive exit":    func(c *api.ToolCall) { *c.Status.ExitCode = 1 },
		"zero exit":        func(c *api.ToolCall) { *c.Status.ExitCode = 0 },
		"missing exit":     func(c *api.ToolCall) { c.Status.ExitCode = nil },
		"missing finished": func(c *api.ToolCall) { c.Status.FinishedAt = nil },
		"zero finished":    func(c *api.ToolCall) { c.Status.FinishedAt = &metav1.Time{} },
		"stream":           func(c *api.ToolCall) { c.Spec.Mode = api.ToolCallModeStream },
		"interactive":      func(c *api.ToolCall) { c.Spec.Mode = api.ToolCallModeInteractive },
		"implicit mode":    func(c *api.ToolCall) { c.Spec.Mode = "" },
		"other error": func(c *api.ToolCall) {
			c.Status.Conditions[2].Message = "dispatch may already have executed; outcome indeterminate\nDesktop bridge: context canceled"
		},
		"EOF": func(c *api.ToolCall) {
			c.Status.Conditions[2].Message = "dispatch may already have executed; outcome indeterminate\nDesktop bridge: EOF"
		},
		"wrong endpoint": func(c *api.ToolCall) {
			c.Status.Conditions[2].Message = "dispatch may already have executed; outcome indeterminate\n" + `Post "https://192.168.64.8:5053/exec": Desktop bridge: execution disabled by local stop`
		},
		"wrong route": func(c *api.ToolCall) {
			c.Status.Conditions[2].Message = "dispatch may already have executed; outcome indeterminate\n" + `Post "https://192.168.64.9:5053/recover": Desktop bridge: execution disabled by local stop`
		},
		"prewarmed":            func(c *api.ToolCall) { c.Status.Execution.Sandbox.Prewarmed = true },
		"extra text":           func(c *api.ToolCall) { c.Status.Conditions[2].Message += "\nextra" },
		"wrong reason":         func(c *api.ToolCall) { c.Status.Conditions[2].Reason = api.ReasonExecClosed },
		"running":              func(c *api.ToolCall) { c.Status.Conditions[1].Status = metav1.ConditionTrue },
		"wrong running reason": func(c *api.ToolCall) { c.Status.Conditions[1].Reason = "Other" },
		"not validated":        func(c *api.ToolCall) { c.Status.Conditions[0].Status = metav1.ConditionFalse },
		"wrong attempt":        func(c *api.ToolCall) { c.Status.Execution.AttemptID = "other" },
		"wrong handle":         func(c *api.ToolCall) { c.Status.Execution.Sandbox.Ref = "other" },
		"wrong kind":           func(c *api.ToolCall) { c.Status.Execution.SandboxKind = "pod" },
		"wrong binding kind":   func(c *api.ToolCall) { c.Status.Execution.Sandbox.Kind = "pod" },
		"no binding":           func(c *api.ToolCall) { c.Status.Execution.Sandbox = nil },
		"no execution":         func(c *api.ToolCall) { c.Status.Execution = nil },
		"pending":              func(c *api.ToolCall) { c.Status.Execution.DispatchState = "pending" },
	}
	for _, kind := range []string{api.ToolCallConditionSucceeded, api.ToolCallConditionTimeout, api.ToolCallConditionCanceled} {
		cases[kind] = func(c *api.ToolCall) {
			c.Status.Conditions = append(c.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionTrue})
		}
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := adminStopSyncLocalStop()
			mutate(c)
			require.Error(t, validateAdminStopTerminal(c, "attempt", "bound", "https://192.168.64.9:5053"))
		})
	}
	require.Error(t, validateAdminStopTerminal(adminStopSyncLocalStop(), "", "bound", "https://192.168.64.9:5053"))
	require.Error(t, validateAdminStopTerminal(adminStopSyncLocalStop(), "attempt", "", "https://192.168.64.9:5053"))
}
