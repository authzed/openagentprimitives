package desktopvm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	toolsexec "github.com/authzed/openagentprimitives/pkg/tools/exec"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/authzed/openagentprimitives/pkg/tools/vmguest"
)

type Runtime struct{ config Config }
type handleIdentity struct {
	Handle host.Handle
	Scope  executionlease.Scope
}

func (r *Runtime) handle(h sandboxkinds.Handle) (handleIdentity, error) {
	var id handleIdentity
	if h.Kind != Name || h.Prewarmed || len(h.Ref) > 8192 || r.config.Client == nil {
		return id, fmt.Errorf("invalid Desktop invocation handle")
	}
	data, err := base64.RawURLEncoding.DecodeString(h.Ref)
	if err != nil {
		return id, err
	}
	if err = json.Unmarshal(data, &id); err != nil {
		return id, err
	}
	if err = id.Scope.Validate(); err != nil {
		return id, err
	}
	if id.Scope.InstallationID != r.config.InstallationID || len(id.Handle) != 64 {
		return id, fmt.Errorf("Desktop handle installation mismatch")
	}
	return id, nil
}
func makeHandle(h host.Handle, s executionlease.Scope) (sandboxkinds.Handle, error) {
	data, err := json.Marshal(handleIdentity{Handle: h, Scope: s})
	if err != nil {
		return sandboxkinds.Handle{}, err
	}
	return sandboxkinds.Handle{Kind: Name, Ref: base64.RawURLEncoding.EncodeToString(data)}, nil
}
func (r *Runtime) call(ctx context.Context, h sandboxkinds.Handle, method string, req host.BridgeRequest) (host.BridgeResponse, error) {
	id, err := r.handle(h)
	if err != nil {
		return host.BridgeResponse{}, err
	}
	req.Handle = id.Handle
	req.Scope = id.Scope
	return r.config.Client.Call(ctx, method, req)
}
func (*Runtime) Ensure(context.Context, sandboxkinds.EnsureRequest) (sandboxkinds.Handle, error) {
	return sandboxkinds.Handle{}, fmt.Errorf("desktop-vm does not support session ownership")
}
func (r *Runtime) RecoverInvocation(ctx context.Context, id sandboxkinds.InvocationIdentity) (sandboxkinds.Handle, error) {
	if r.config.Client == nil {
		return sandboxkinds.Handle{}, fmt.Errorf("Desktop bridge unavailable")
	}
	scope := executionlease.Scope{InstallationID: r.config.InstallationID, OwnerUID: string(id.OwnerUID), ToolCallUID: string(id.ToolCallUID), AttemptID: id.AttemptID, PolicyDigest: id.PolicyDigest}
	if err := scope.Validate(); err != nil {
		return sandboxkinds.Handle{}, err
	}
	response, err := r.config.Client.Call(ctx, "recover", host.BridgeRequest{Scope: scope})
	if err != nil {
		return sandboxkinds.Handle{}, err
	}
	return makeHandle(response.Handle, scope)
}
func (r *Runtime) EnsureInvocation(ctx context.Context, req sandboxkinds.InvocationRequest) (sandboxkinds.Handle, error) {
	if err := host.ValidateDesktopInvocation(req); err != nil {
		return sandboxkinds.Handle{}, err
	}
	h, err := r.RecoverInvocation(ctx, sandboxkinds.InvocationIdentity{OwnerUID: req.OwnerUID, ToolCallUID: req.ToolCallUID, AttemptID: req.AttemptID, PolicyDigest: req.PolicyDigest})
	if err != nil {
		return h, err
	}
	response, err := r.call(ctx, h, "ensure", host.BridgeRequest{Invocation: &req})
	if err != nil {
		return h, err
	}
	id, err := r.handle(h)
	if err != nil {
		return h, err
	}
	if response.Handle != id.Handle {
		return h, fmt.Errorf("Desktop logical handle changed")
	}
	return h, nil
}
func (r *Runtime) ExecutionChallenge(ctx context.Context, h sandboxkinds.Handle, s executionlease.Scope, absolute time.Time) (executionlease.RenewalRequest, error) {
	id, err := r.handle(h)
	if err != nil {
		return executionlease.RenewalRequest{}, err
	}
	if id.Scope != s {
		return executionlease.RenewalRequest{}, fmt.Errorf("Desktop challenge scope mismatch")
	}
	out, err := r.call(ctx, h, "challenge", host.BridgeRequest{Expiry: absolute})
	return out.Challenge, err
}
func (r *Runtime) AcceptExecutionGrant(ctx context.Context, h sandboxkinds.Handle, g executionlease.Grant) error {
	_, err := r.call(ctx, h, "grant", host.BridgeRequest{Grant: g})
	return err
}
func (r *Runtime) Revoke(ctx context.Context, h sandboxkinds.Handle, req sandboxkinds.RevocationRequest) error {
	_, err := r.call(ctx, h, "revoke", host.BridgeRequest{Revocation: host.RevocationRequest{OwnerUID: string(req.OwnerUID), AttemptID: req.AttemptID, Generation: req.AuthorityGeneration, Reason: req.Reason}})
	return err
}
func (r *Runtime) Status(ctx context.Context, h sandboxkinds.Handle) (sandboxkinds.Status, error) {
	out, err := r.call(ctx, h, "status", host.BridgeRequest{})
	if err != nil {
		return sandboxkinds.Status{}, err
	}
	s := out.State
	status := sandboxkinds.Status{Reason: string(s.Phase), Message: s.Error, Invocation: &sandboxkinds.InvocationObservation{CleanupError: s.Error}}
	if !s.TerminatedAt.IsZero() {
		status.Invocation.TerminatedAt = &s.TerminatedAt
	}
	if !s.CleanedAt.IsZero() {
		status.Invocation.CleanupCompletedAt = &s.CleanedAt
	}
	if !s.RevokedAt.IsZero() {
		status.Invocation.RevokedAt = &s.RevokedAt
	}
	if s.Revoked {
		status.Reason = "Revoked"
	}
	switch s.Phase {
	case host.Ready:
		status.Phase = sandboxkinds.PhaseReady
	case host.Gone:
		status.Phase = sandboxkinds.PhaseGone
	case host.Reserved, host.Starting:
		status.Phase = sandboxkinds.PhasePending
		status.RequiresPolling = true
	default:
		status.Phase = sandboxkinds.PhaseFailed
	}
	if s.Revoked && status.Phase == sandboxkinds.PhaseReady {
		status.Phase = sandboxkinds.PhaseFailed
	}
	return status, nil
}
func (r *Runtime) Teardown(ctx context.Context, h sandboxkinds.Handle) error {
	_, err := r.call(ctx, h, "destroy", host.BridgeRequest{})
	return err
}
func (*Runtime) Watches() []sandboxkinds.Watch { return nil }
func (r *Runtime) Executor(h sandboxkinds.Handle) (toolsexec.Executor, error) {
	if _, err := r.handle(h); err != nil {
		return nil, err
	}
	return boundExecutor{runtime: r, handle: h}, nil
}

type boundExecutor struct {
	runtime *Runtime
	handle  sandboxkinds.Handle
}

func (e boundExecutor) Exec(ctx context.Context, req toolsexec.Request) (toolsexec.Result, error) {
	var data []byte
	if req.Stdin != nil {
		var err error
		data, err = io.ReadAll(io.LimitReader(req.Stdin, (256<<10)+1))
		if err != nil {
			return toolsexec.Result{ExitCode: -1}, err
		}
		if len(data) > 256<<10 {
			return toolsexec.Result{ExitCode: -1}, fmt.Errorf("Desktop stdin exceeds limit")
		}
	}
	response, err := e.runtime.call(ctx, e.handle, "exec", host.BridgeRequest{Command: req.Command, Env: req.Env, Stdin: data})
	if err != nil {
		return toolsexec.Result{ExitCode: -1}, errors.Join(vmguest.ErrIndeterminate, err)
	}
	return response.Result, nil
}

func (e boundExecutor) StreamExec(ctx context.Context, req toolsexec.Request) (*toolsexec.Stream, error) {
	if req.Stdin == nil {
		return nil, fmt.Errorf("Desktop VM requires finite streaming stdin")
	}
	data, err := io.ReadAll(io.LimitReader(req.Stdin, (256<<10)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 256<<10 {
		return nil, fmt.Errorf("Desktop stdin exceeds limit")
	}
	id, err := e.runtime.handle(e.handle)
	if err != nil {
		return nil, err
	}
	return e.runtime.config.Client.StreamExec(ctx, host.BridgeRequest{Scope: id.Scope, Handle: id.Handle, Command: req.Command, Env: req.Env, Stdin: bytes.Clone(data)})
}

var _ toolsexec.StreamingExecutor = boundExecutor{}

var _ sandboxkinds.Runtime = (*Runtime)(nil)
var _ sandboxkinds.InvocationRuntime = (*Runtime)(nil)
var _ sandboxkinds.RevocableRuntime = (*Runtime)(nil)
