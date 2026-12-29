//go:build darwin && arm64

package vz

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// relaySSH owns one boot's authenticated transport, never a reconnect policy.
// Operations are serialized; cancellation can close raw without waiting on gate.
type relaySSH struct {
	raw      net.Conn
	client   *ssh.Client
	address  string
	gate     chan struct{}
	mu       sync.Mutex
	failure  error
	once     sync.Once
	closeErr error
}

func (s *relaySSH) Close() error {
	s.mu.Lock()
	if s.failure == nil {
		s.failure = net.ErrClosed
	}
	s.mu.Unlock()
	s.once.Do(func() {
		if s.raw != nil {
			s.closeErr = s.raw.Close()
			if errors.Is(s.closeErr, net.ErrClosed) {
				s.closeErr = nil
			}
		}
	})
	return s.closeErr
}
func (s *relaySSH) poison(cause error) error {
	s.mu.Lock()
	if s.failure == nil {
		s.failure = cause
	}
	s.mu.Unlock()
	return errors.Join(cause, s.Close())
}
func (s *relaySSH) perform(ctx context.Context, allowFetchExit bool, fn func() ([]byte, error)) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, s.poison(ctx.Err())
	case <-s.gate:
	}
	defer func() { s.gate <- struct{}{} }()
	s.mu.Lock()
	failure := s.failure
	s.mu.Unlock()
	if failure != nil {
		return nil, fmt.Errorf("retained SSH transport unavailable: %w", failure)
	}
	if err := ctx.Err(); err != nil {
		return nil, s.poison(err)
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return nil, s.poison(fmt.Errorf("bounded SSH operation requires a deadline"))
	}
	if err := s.raw.SetDeadline(deadline); err != nil {
		return nil, s.poison(err)
	}
	canceled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = s.poison(ctx.Err()); close(canceled) })
	out, err := fn()
	if !stop() {
		<-canceled
	} // Quiesce callback before clearing the shared deadline.
	if cause := ctx.Err(); cause != nil {
		return nil, s.poison(cause)
	}
	if !time.Now().Before(deadline) {
		return nil, s.poison(context.DeadlineExceeded)
	}
	if err != nil {
		var missing kubeconfigNotReadyError
		if !allowFetchExit || !errors.As(err, &missing) {
			return nil, s.poison(err)
		}
	}
	if clearErr := s.raw.SetDeadline(time.Time{}); clearErr != nil {
		return nil, s.poison(errors.Join(err, clearErr))
	}
	return out, err
}
func (s *relaySSH) session(command string) ([]byte, error) {
	session, err := s.client.NewSession()
	if err != nil {
		return nil, err
	}
	defer session.Close()
	var out, stderr bytes.Buffer
	session.Stdout = &out
	session.Stderr = &stderr
	// Fixed commands only. Do not echo stdout, stderr or credentials in errors.
	if err := session.Run(command); err != nil {
		var exit *ssh.ExitError
		if command == "cat "+k3sKubeconfigGuestPath && errors.As(err, &exit) && exit.ExitStatus() == 1 && strings.TrimSpace(stderr.String()) == "cat: "+k3sKubeconfigGuestPath+": No such file or directory" {
			return nil, kubeconfigNotReadyError{fmt.Errorf("kubeconfig not yet present: %w", err)}
		}
		return nil, err
	}
	if command == "cat "+k3sKubeconfigGuestPath && out.Len() == 0 {
		return nil, kubeconfigNotReadyError{fmt.Errorf("kubeconfig not yet written")}
	}
	return out.Bytes(), nil
}
func (s *relaySSH) relay(ctx context.Context, enabled bool) error {
	opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	command, ack := relayCommand(enabled)
	_, err := s.perform(opCtx, false, func() ([]byte, error) {
		out, err := s.session(command)
		if err == nil && strings.TrimSpace(string(out)) != ack {
			return nil, fmt.Errorf("relay command acknowledgement missing or invalid")
		}
		return out, err
	})
	if err != nil {
		return fmt.Errorf("Desktop execution relay %s over retained SSH: %w", ack, err)
	}
	return nil
}
func relayCommand(enabled bool) (string, string) {
	if enabled {
		return "test -x /usr/local/bin/apvmrelay && systemctl start apvmrelay.service && systemctl is-active --quiet apvmrelay.service && printf started", "started"
	}
	return "systemctl stop apvmrelay.service && printf stopped", "stopped"
}

func (p *Provider) relayGeneration() uint64 { p.mu.Lock(); defer p.mu.Unlock(); return p.relayBoot }
func (p *Provider) publishRelaySSH(generation uint64, owner *relaySSH) error {
	p.mu.Lock()
	if p.relayBoot != generation || p.relay != nil || p.relayPending != owner {
		p.mu.Unlock()
		return errors.Join(fmt.Errorf("SSH bootstrap generation changed or already owned"), owner.Close())
	}
	p.relay = owner
	p.relayPending = nil
	p.mu.Unlock()
	return nil
}

// Opt-out preserves the original one-shot fetch behavior. Opt-in publishes only
// the successful early authenticated client, after clearing its fetch deadline.
func (p *Provider) kubeconfigSSH(ctx context.Context, addr string, cfg *ssh.ClientConfig, budget, interval, attempt time.Duration) ([]byte, error) {
	if !p.cfg.RetainExecutionSSH {
		return pollKubeconfigOverSSH(ctx, addr, cfg, k3sKubeconfigGuestPath, budget, interval, attempt)
	}
	p.mu.Lock()
	generation, owner, pending := p.relayBoot, p.relay, p.relayPending
	p.mu.Unlock()
	if pending != nil {
		return nil, fmt.Errorf("bootstrap SSH already pending or failed; explicit restart required")
	}
	published := owner != nil
	if owner != nil && owner.address != addr {
		return nil, fmt.Errorf("retained SSH belongs to a different guest endpoint")
	}
	waitCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var lastErr error
	for {
		if err := waitCtx.Err(); err != nil {
			if owner != nil && !published {
				_ = owner.Close()
			}
			return nil, fmt.Errorf("waiting for bootstrap SSH: %w (last failure: %v)", err, lastErr)
		}
		if p.relayGeneration() != generation {
			if owner != nil && !published {
				_ = owner.Close()
			}
			return nil, fmt.Errorf("SSH bootstrap VM generation changed")
		}
		opCtx, opCancel := context.WithTimeout(waitCtx, attempt)
		if owner == nil {
			conn, err := p.dialRelaySSH(opCtx, addr)
			if err != nil {
				lastErr = err
				opCancel()
				if err := waitRelayRetry(waitCtx, interval); err != nil {
					continue
				}
				continue
			}
			owner = &relaySSH{raw: &relaySSHConn{Conn: conn}, address: addr, gate: make(chan struct{}, 1)}
			owner.gate <- struct{}{}
			p.mu.Lock()
			if p.relayBoot != generation || p.relay != nil || p.relayPending != nil {
				p.mu.Unlock()
				opCancel()
				return nil, errors.Join(fmt.Errorf("SSH bootstrap generation changed or already owned"), owner.Close())
			}
			p.relayPending = owner
			p.mu.Unlock()
		}
		out, err := owner.perform(opCtx, true, func() ([]byte, error) {
			if owner.client == nil {
				transport, channels, requests, err := ssh.NewClientConn(owner.raw, addr, cfg)
				if err != nil {
					return nil, fmt.Errorf("SSH handshake: %w", err)
				}
				owner.client = ssh.NewClient(transport, channels, requests)
			}
			return owner.session("cat " + k3sKubeconfigGuestPath)
		})
		opCancel()
		if err == nil && len(out) > 0 {
			if err := waitCtx.Err(); err != nil {
				if !published {
					_ = owner.Close()
				}
				return nil, err
			}
			if !published {
				if err := p.publishRelaySSH(generation, owner); err != nil {
					return nil, err
				}
			}
			return out, nil
		}
		if err != nil && owner.client != nil {
			var missing kubeconfigNotReadyError
			if !errors.As(err, &missing) {
				if !published {
					_ = owner.Close()
				}
				return nil, err
			}
		}
		lastErr = err
		if lastErr == nil {
			lastErr = fmt.Errorf("kubeconfig not yet written")
		}
		if owner.client == nil {
			_ = owner.Close()
			p.mu.Lock()
			if p.relayPending == owner {
				p.relayPending = nil
			}
			p.mu.Unlock()
			owner = nil
		}
		_ = waitRelayRetry(waitCtx, interval)
	}
}
func waitRelayRetry(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// The SSH library and provider can both close the transport; only this wrapper
// releases the owned raw descriptor, once.
type relaySSHConn struct {
	net.Conn
	once sync.Once
	err  error
}

func (c *relaySSHConn) Close() error { c.once.Do(func() { c.err = c.Conn.Close() }); return c.err }

func (p *Provider) dialRelaySSH(ctx context.Context, addr string) (net.Conn, error) {
	if p.relayDial != nil {
		return p.relayDial(ctx, addr)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
}
