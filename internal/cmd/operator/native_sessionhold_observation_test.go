package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Only selected API diagnostics and real journal identity; no ToolCall spec,
// grants, ownership token, arbitrary payload or output are copied.
type holdCallObservation struct {
	UID                types.UID
	Attempt            string
	Handle             host.Handle
	OwnershipDirectory string
	AbsoluteDeadline   time.Time
	DispatchState      string
	RevocationState    string
	CleanupState       string
	Conditions         []metav1.Condition
}

func holdDiagnostic(s string) string {
	if len(s) > 512 {
		return s[:512]
	}
	return s
}

// Identity and terminal/retry diagnostics are independent of stdout/Ready.
// This projection does not decide whether the native prehold gate qualifies.
func holdObserveCall(tc *api.ToolCall, r *host.Record) (holdCallObservation, error) {
	observed := holdCallObservation{UID: tc.UID}
	if e := tc.Status.Execution; e != nil {
		observed.Attempt = e.AttemptID
		observed.AbsoluteDeadline = e.AbsoluteDeadline.Time
		observed.DispatchState = e.DispatchState
		observed.RevocationState = e.RevocationState
		observed.CleanupState = e.CleanupState
	}
	if r != nil {
		if r.Scope.ToolCallUID != string(tc.UID) {
			return observed, fmt.Errorf("journal ToolCall UID does not match observed API call")
		}
		observed.Attempt = r.Scope.AttemptID
		observed.Handle = r.Ownership.Handle
		observed.OwnershipDirectory = r.Ownership.Directory
		if observed.AbsoluteDeadline.IsZero() {
			observed.AbsoluteDeadline = r.AbsoluteExpiry
		}
	}
	var terminal error
	for _, condition := range tc.Status.Conditions {
		isTerminal := condition.Type == api.ToolCallConditionFailed || condition.Type == api.ToolCallConditionTimeout || condition.Type == api.ToolCallConditionCanceled || condition.Type == api.ToolCallConditionSucceeded
		if !isTerminal && condition.Type != api.ToolCallConditionReconcileRetrying {
			continue
		}
		condition.Type = holdDiagnostic(condition.Type)
		condition.Reason = holdDiagnostic(condition.Reason)
		condition.Message = holdDiagnostic(condition.Message)
		if len(observed.Conditions) < 8 {
			observed.Conditions = append(observed.Conditions, condition)
		}
		if isTerminal && condition.Status == metav1.ConditionTrue && terminal == nil {
			terminal = fmt.Errorf("ToolCall terminal before hold: %s/%s: %s", condition.Type, condition.Reason, condition.Message)
		}
	}
	return observed, terminal
}

func TestNativeSessionHoldObservationRetainsIdentityBeforeMarker(t *testing.T) {
	absolute := time.Date(2030, 1, 1, 0, 3, 0, 0, time.UTC)
	tc := &api.ToolCall{ObjectMeta: metav1.ObjectMeta{UID: "observed-call"}, Status: api.ToolCallStatus{Execution: &api.InvocationExecutionStatus{AttemptID: "observed-attempt", AbsoluteDeadline: metav1.NewTime(absolute), DispatchState: "pending"}}}
	record := &host.Record{Ownership: host.Ownership{Handle: "observed-handle", Directory: "/private/tmp/owned/journal-guests/observed-handle"}, AbsoluteExpiry: absolute}
	record.Scope.ToolCallUID = string(tc.UID)
	record.Scope.AttemptID = tc.Status.Execution.AttemptID
	observation, err := holdObserveCall(tc, record)
	require.NoError(t, err)
	require.Equal(t, tc.UID, observation.UID)
	require.Equal(t, record.Scope.AttemptID, observation.Attempt)
	require.Equal(t, record.Ownership.Handle, observation.Handle)
	require.Equal(t, record.Ownership.Directory, observation.OwnershipDirectory)
	require.Equal(t, absolute, observation.AbsoluteDeadline)
	require.Equal(t, "pending", observation.DispatchState)
}
func TestNativeSessionHoldObservationReportsActualTerminalBeforeMarker(t *testing.T) {
	for _, kind := range []string{api.ToolCallConditionFailed, api.ToolCallConditionTimeout, api.ToolCallConditionCanceled, api.ToolCallConditionSucceeded} {
		t.Run(kind, func(t *testing.T) {
			tc := &api.ToolCall{Status: api.ToolCallStatus{Conditions: []metav1.Condition{{Type: kind, Status: metav1.ConditionTrue, Reason: "SandboxUnresolved", Message: "Desktop bridge: real binding error"}}}}
			observation, err := holdObserveCall(tc, nil)
			require.ErrorContains(t, err, "SandboxUnresolved")
			require.ErrorContains(t, err, "Desktop bridge: real binding error")
			require.Len(t, observation.Conditions, 1)
			require.Equal(t, tc.Status.Conditions[0], observation.Conditions[0])
		})
	}
}
func TestNativeSessionHoldObservationRetainsBoundedRetryWithoutTerminalFailure(t *testing.T) {
	message := strings.Repeat("x", 1024)
	tc := &api.ToolCall{Status: api.ToolCallStatus{Conditions: []metav1.Condition{{Type: api.ToolCallConditionReconcileRetrying, Status: metav1.ConditionTrue, Reason: "ToolCallReconcileError", Message: message}, {Type: api.ToolCallConditionFailed, Status: metav1.ConditionFalse, Reason: "Pending", Message: "not terminal"}}}}
	observation, err := holdObserveCall(tc, nil)
	require.NoError(t, err)
	require.Len(t, observation.Conditions, 2)
	require.Len(t, observation.Conditions[0].Message, 512)
	require.Equal(t, message, tc.Status.Conditions[0].Message, "observation must not mutate API object")
}
func TestNativeSessionHoldObservationRejectsForeignJournalIdentity(t *testing.T) {
	tc := &api.ToolCall{ObjectMeta: metav1.ObjectMeta{UID: "owned-call"}}
	record := &host.Record{}
	record.Scope.ToolCallUID = "foreign-call"
	_, err := holdObserveCall(tc, record)
	require.Error(t, err)
}

// Fixed observations for this fixture's two existing blocking boundaries.
type holdOperationObservation struct {
	Before, After, ContextDeadline, AbsoluteDeadline time.Time
	Error                                            string
}

func holdStartedOperation(ctx context.Context, absolute time.Time) holdOperationObservation {
	deadline, _ := ctx.Deadline()
	return holdOperationObservation{Before: time.Now(), ContextDeadline: deadline, AbsoluteDeadline: absolute}
}
func (o *holdOperationObservation) finished(err error) {
	o.After = time.Now()
	if err != nil {
		o.Error = holdDiagnostic(err.Error())
	}
}

type holdIOObservation struct {
	Calls, Returns, Bytes                                          int64
	LastStartedAt, LastReturnedAt                                  time.Time
	LastError                                                      string
	HealthHeader, EmptyOKHeader, ExecHeader, StdoutHeader, Invalid bool
}
type holdStreamObservation struct {
	Read, Write holdIOObservation
	MarkerAt    time.Time
}

// Private framing cursor retains only a six-byte header and skips payloads.
// These flags identify transport headers, never successful Health/dispatch.
type holdIOProgress struct {
	holdIOObservation
	header    [6]byte
	headerN   int
	remaining uint32
}

func (p *holdIOProgress) begin() { p.Calls++; p.LastStartedAt = time.Now() }
func (p *holdIOProgress) returned(data []byte, errorText string) {
	p.Returns++
	p.Bytes += int64(len(data))
	p.LastReturnedAt = time.Now()
	if errorText != "" {
		p.LastError = errorText
	}
	for len(data) > 0 && !p.Invalid {
		if p.remaining > 0 {
			n := min(len(data), int(p.remaining))
			p.remaining -= uint32(n)
			data = data[n:]
			continue
		}
		n := min(len(data), 6-p.headerN)
		copy(p.header[p.headerN:], data[:n])
		p.headerN += n
		data = data[n:]
		if p.headerN < 6 {
			continue
		}
		p.headerN = 0
		operation := p.header[1]
		p.remaining = binary.BigEndian.Uint32(p.header[2:])
		if p.header[0] != 1 || operation < 1 || operation > 15 || p.remaining > 1<<20 {
			p.Invalid = true
			continue
		}
		switch operation {
		case 1:
			p.ExecHeader = true
		case 4:
			p.StdoutHeader = true
		case 12:
			if p.remaining == 0 {
				p.EmptyOKHeader = true
			}
		case 13:
			if p.remaining == 0 {
				p.HealthHeader = true
			}
		}
	}
}
func (r *holdReadTap) snapshot() holdStreamObservation {
	r.mu.Lock()
	defer r.mu.Unlock()
	return holdStreamObservation{Read: r.read.holdIOObservation, Write: r.write.holdIOObservation, MarkerAt: r.observed}
}
func (r *holdReadTap) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.write.begin()
	r.mu.Unlock()
	n, err := r.ReadWriteCloser.Write(p)
	errorText := ""
	if err != nil {
		errorText = holdDiagnostic(err.Error())
	}
	r.mu.Lock()
	r.write.returned(p[:n], errorText)
	r.mu.Unlock()
	return n, err
}

type holdErrorWriter struct {
	io.Reader
	writeN   int
	writeErr error
}

func (r *holdErrorWriter) Write(p []byte) (int, error) {
	if r.writeN >= 0 {
		return r.writeN, r.writeErr
	}
	return len(p), nil
}
func (r *holdErrorWriter) Close() error { return nil }

func TestNativeSessionHoldObservationPreservesOriginalOperationDeadlines(t *testing.T) {
	absolute := time.Date(2030, 1, 1, 0, 3, 0, 0, time.UTC)
	ctx, cancel := context.WithDeadline(context.Background(), absolute.Add(-time.Second))
	defer cancel()
	before, _ := ctx.Deadline()
	operation := holdStartedOperation(ctx, absolute)
	operation.finished(io.ErrUnexpectedEOF)
	require.Equal(t, absolute, operation.AbsoluteDeadline)
	require.Equal(t, before, operation.ContextDeadline)
	after, _ := ctx.Deadline()
	require.Equal(t, before, after)
	require.ErrorContains(t, errors.New(operation.Error), "unexpected EOF")
	require.False(t, operation.Before.IsZero())
	require.False(t, operation.After.Before(operation.Before))
}
func TestNativeSessionHoldObservationCapturesHealthHeadersAndForwardsPartialErrors(t *testing.T) {
	reply := holdTestFrame(12, nil)
	transport := &holdErrorWriter{Reader: bytes.NewReader(reply), writeN: -1}
	tap := &holdReadTap{ReadWriteCloser: transport}
	request := holdTestFrame(13, nil)
	for _, part := range [][]byte{request[:2], request[2:]} {
		n, err := tap.Write(part)
		require.NoError(t, err)
		require.Len(t, part, n)
	}
	var got []byte
	b := make([]byte, 2)
	for {
		n, err := tap.Read(b)
		got = append(got, b[:n]...)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
	}
	require.Equal(t, reply, got)
	snapshot := tap.snapshot()
	require.True(t, snapshot.Write.HealthHeader)
	require.True(t, snapshot.Read.EmptyOKHeader)
	require.EqualValues(t, 6, snapshot.Read.Bytes)
	require.EqualValues(t, 6, snapshot.Write.Bytes)
	require.Equal(t, "EOF", snapshot.Read.LastError)
	require.True(t, snapshot.MarkerAt.IsZero())
	transport.writeN = 2
	transport.writeErr = io.ErrShortWrite
	n, err := tap.Write(request[:3])
	require.Equal(t, 2, n)
	require.ErrorIs(t, err, io.ErrShortWrite)
	require.Equal(t, io.ErrShortWrite.Error(), tap.snapshot().Write.LastError)
}
func TestNativeSessionHoldObservationDoesNotRecognizePayloadAsProtocolHeader(t *testing.T) {
	nested := append(holdTestFrame(12, nil), holdTestFrame(13, nil)...)
	input := holdTestFrame(5, nested)
	tap := &holdReadTap{ReadWriteCloser: holdTapInput{bytes.NewReader(input)}}
	got, err := io.ReadAll(tap)
	require.NoError(t, err)
	require.Equal(t, input, got)
	snapshot := tap.snapshot()
	require.False(t, snapshot.Read.EmptyOKHeader)
	require.False(t, snapshot.Read.HealthHeader)
	require.True(t, snapshot.MarkerAt.IsZero())
}

func TestNativeSessionHoldObservationKeepsAPIBudgetWhileJournalIsReserved(t *testing.T) {
	absolute := time.Date(2030, 1, 1, 0, 3, 0, 0, time.UTC)
	tc := &api.ToolCall{ObjectMeta: metav1.ObjectMeta{UID: "reserved-call"}, Status: api.ToolCallStatus{Execution: &api.InvocationExecutionStatus{AbsoluteDeadline: metav1.NewTime(absolute)}}}
	record := &host.Record{}
	record.Scope.ToolCallUID = string(tc.UID)
	observation, err := holdObserveCall(tc, record)
	require.NoError(t, err)
	require.Equal(t, absolute, observation.AbsoluteDeadline)
}

type holdBlockedRead struct{ entered, release chan struct{} }

func (r *holdBlockedRead) Read([]byte) (int, error)    { close(r.entered); <-r.release; return 0, io.EOF }
func (r *holdBlockedRead) Write(p []byte) (int, error) { return len(p), nil }
func (r *holdBlockedRead) Close() error                { return nil }
func TestNativeSessionHoldObservationSnapshotsBlockedIOWithoutWaiting(t *testing.T) {
	transport := &holdBlockedRead{entered: make(chan struct{}), release: make(chan struct{})}
	tap := &holdReadTap{ReadWriteCloser: transport}
	done := make(chan struct{})
	go func() { _, _ = tap.Read(make([]byte, 6)); close(done) }()
	<-transport.entered
	defer func() { close(transport.release); <-done }()
	snapshots := make(chan holdStreamObservation, 1)
	go func() { snapshots <- tap.snapshot() }()
	select {
	case snapshot := <-snapshots:
		require.EqualValues(t, 1, snapshot.Read.Calls)
		require.Zero(t, snapshot.Read.Returns)
	case <-time.After(time.Second):
		t.Fatal("observation held a mutex across underlying blocked IO")
	}
}
