package desktopvm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"

	toolsexec "github.com/authzed/openagentprimitives/pkg/tools/exec"
	"github.com/authzed/openagentprimitives/pkg/tools/vmguest"
)

// bridgeStreamFrame is an ordered, bounded HTTP response protocol. The start
// frame acknowledges guest dispatch; a missing terminal frame is indeterminate.
type bridgeStreamFrame struct {
	Type     string `json:"type"`
	Data     []byte `json:"data,omitempty"`
	ExitCode int32  `json:"exitCode,omitempty"`
	Error    string `json:"error,omitempty"`
}

const bridgeStreamChunk = 32 << 10

func (b *Bridge) stream(w http.ResponseWriter, r *http.Request) {
	var request BridgeRequest
	if err := strictJSON(http.MaxBytesReader(w, r.Body, bridgeRequestLimit), &request); err != nil {
		http.Error(w, "invalid bounded bridge request", http.StatusBadRequest)
		return
	}
	ctx, release, err := b.enterOperation(r.Context(), "/stream")
	if err != nil {
		writeBridgeError(w, err)
		return
	}
	defer release()
	record, err := b.scope(request.Handle, request.Scope)
	if err == nil {
		err = b.operationError("/stream")
	}
	if err == nil {
		if record.AbsoluteExpiry.IsZero() || !b.cfg.Broker.clock.Now().Wall.Before(record.AbsoluteExpiry) {
			err = fmt.Errorf("attempt expired: %w", context.DeadlineExceeded)
		}
	}
	if err == nil {
		var state State
		state, err = b.cfg.Broker.Status(ctx, request.Handle)
		if err == nil && (state.Phase != Ready || state.Revoked) {
			err = fmt.Errorf("attempt is not executable")
		}
	}
	if err != nil {
		writeBridgeError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, record.AbsoluteExpiry.Sub(b.cfg.Broker.clock.Now().Wall))
	defer cancel()
	guest, err := b.boundGuest(ctx, request.Handle)
	if err != nil {
		writeBridgeError(w, err)
		return
	}
	stream, err := guest.StreamExec(ctx, toolsexec.Request{Command: request.Command, Env: request.Env, Stdin: bytes.NewReader(request.Stdin)})
	if err != nil {
		if value, ok := b.guests.Load(request.Handle); ok {
			value.(*guestBinding).reportFailure(guestExec, err)
		}
		writeBridgeError(w, err)
		return
	}
	defer stream.Close()
	w.Header().Set("Content-Type", "application/x-ndjson")
	encoder := json.NewEncoder(w)
	var writeMu sync.Mutex
	write := func(frame bridgeStreamFrame) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if err := encoder.Encode(frame); err != nil {
			return err
		}
		return http.NewResponseController(w).Flush()
	}
	if err := write(bridgeStreamFrame{Type: "start"}); err != nil {
		return
	}
	var readers sync.WaitGroup
	copyOutput := func(kind string, source io.Reader) {
		defer readers.Done()
		buf := make([]byte, bridgeStreamChunk)
		for {
			n, err := source.Read(buf)
			if n > 0 {
				if write(bridgeStreamFrame{Type: kind, Data: bytes.Clone(buf[:n])}) != nil {
					cancel()
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	readers.Add(2)
	go copyOutput("stdout", stream.Stdout)
	go copyOutput("stderr", stream.Stderr)
	result, waitErr := stream.Wait()
	readers.Wait()
	if decision := b.operationError("/stream"); decision != nil {
		waitErr = errors.Join(waitErr, decision)
	}
	if !b.cfg.Broker.clock.Now().Wall.Before(record.AbsoluteExpiry) {
		waitErr = errors.Join(waitErr, context.DeadlineExceeded)
	}
	terminal := bridgeStreamFrame{Type: "exit", ExitCode: result.ExitCode}
	if waitErr != nil {
		terminal.Error = waitErr.Error()
		terminal.ExitCode = -1
	}
	_ = write(terminal)
}

// StreamExec returns the guest's live stdout and stderr pipes over the
// authenticated Desktop bridge. Fixed stdin is deliberately bounded by the
// caller; the Desktop VM transport does not expose an interactive input pipe.
func (c *BridgeClient) StreamExec(ctx context.Context, request BridgeRequest) (*toolsexec.Stream, error) {
	payload, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	if int64(len(payload)) > bridgeRequestLimit {
		return nil, fmt.Errorf("bridge request exceeds limit")
	}
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/stream", io.NopCloser(bytes.NewReader(payload)))
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := c.client.Do(req)
	if err != nil {
		cancel()
		return nil, errors.Join(vmguest.ErrIndeterminate, err)
	}
	if response.StatusCode != http.StatusOK {
		defer cancel()
		defer response.Body.Close()
		return nil, errors.Join(vmguest.ErrIndeterminate, fmt.Errorf("Desktop bridge refused stream (%d)", response.StatusCode))
	}
	decoder := json.NewDecoder(response.Body)
	var first bridgeStreamFrame
	if err := decoder.Decode(&first); err != nil || first.Type != "start" {
		cancel()
		response.Body.Close()
		return nil, errors.Join(vmguest.ErrIndeterminate, fmt.Errorf("Desktop stream start missing: %v", err))
	}
	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()
	done := make(chan struct{})
	var result toolsexec.Result
	var waitErr error
	var closeOnce sync.Once
	closeStream := func() error {
		closeOnce.Do(func() {
			cancel()
			_ = response.Body.Close()
			_ = stdoutR.Close()
			_ = stderrR.Close()
		})
		return nil
	}
	go func() {
		defer close(done)
		defer response.Body.Close()
		defer cancel()
		var total int64
		for {
			var frame bridgeStreamFrame
			if err := decoder.Decode(&frame); err != nil {
				waitErr = errors.Join(vmguest.ErrIndeterminate, err)
				break
			}
			switch frame.Type {
			case "stdout", "stderr":
				total += int64(len(frame.Data))
				if len(frame.Data) == 0 || len(frame.Data) > bridgeStreamChunk || total > 2<<20 {
					waitErr = errors.Join(vmguest.ErrIndeterminate, vmguest.ErrProtocol)
					break
				}
				writer := stdoutW
				if frame.Type == "stderr" {
					writer = stderrW
				}
				if _, err := writer.Write(frame.Data); err != nil {
					waitErr = errors.Join(vmguest.ErrIndeterminate, err)
					break
				}
			case "exit":
				result.ExitCode = frame.ExitCode
				if frame.Error != "" {
					waitErr = errors.Join(vmguest.ErrIndeterminate, errors.New(frame.Error))
					result.ExitCode = -1
				}
				_ = stdoutW.CloseWithError(waitErr)
				_ = stderrW.CloseWithError(waitErr)
				return
			default:
				waitErr = errors.Join(vmguest.ErrIndeterminate, vmguest.ErrProtocol)
			}
			if waitErr != nil {
				break
			}
		}
		result.ExitCode = -1
		_ = stdoutW.CloseWithError(waitErr)
		_ = stderrW.CloseWithError(waitErr)
	}()
	return &toolsexec.Stream{Stdin: bridgeClosedWriter{}, Stdout: stdoutR, Stderr: stderrR,
		Wait: func() (toolsexec.Result, error) { <-done; return result, waitErr }, Close: closeStream}, nil
}

type bridgeClosedWriter struct{}

func (bridgeClosedWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func (bridgeClosedWriter) Close() error              { return nil }
