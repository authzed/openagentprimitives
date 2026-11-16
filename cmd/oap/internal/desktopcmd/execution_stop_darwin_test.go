//go:build darwin && arm64

package desktopcmd

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStopExecutionRelayFailureDoesNotSkipVMStop(t *testing.T) {
	hostErr, relayErr, vmErr := errors.New("execution cleanup uncertain"), errors.New("retained relay SSH broken"), errors.New("VM stop failed")
	for _, tc := range []struct {
		name              string
		stopErr, downErr  error
		wantDown, stopped bool
	}{
		{"clean", nil, nil, true, true},
		{"relay only", &executionRelayStopError{relayErr}, nil, true, true},
		{"relay and VM failure", &executionRelayStopError{relayErr}, vmErr, true, false},
		{"host cleanup uncertainty", hostErr, nil, false, false},
		{"joined host and relay uncertainty", errors.Join(hostErr, &executionRelayStopError{relayErr}), nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			stopped, err := stopExecutionAndVM(context.Background(), func(context.Context) error { return tc.stopErr }, func(context.Context) error { called = true; return tc.downErr })
			require.Equal(t, tc.wantDown, called)
			require.Equal(t, tc.stopped, stopped)
			if tc.stopErr != nil {
				require.ErrorIs(t, err, tc.stopErr)
			} else if tc.downErr == nil {
				require.NoError(t, err)
			}
			if tc.downErr != nil {
				require.ErrorIs(t, err, tc.downErr)
			}
		})
	}
}

func TestHeadlessShutdownDisposition(t *testing.T) {
	hostErr := errors.New("execution cleanup uncertain")
	relayErr := errors.New("retained relay SSH broken")
	vmErr := errors.New("VM stop uncertain")
	relayStopErr := &executionRelayStopError{relayErr}
	for _, tc := range []struct {
		name             string
		stopErr, downErr error
		wantErrors       []error
		wantWarning      bool
	}{
		{name: "clean shutdown succeeds"},
		{name: "relay only after VM teardown succeeds with warning", stopErr: relayStopErr, wantWarning: true},
		{name: "host uncertainty remains an error after VM teardown", stopErr: hostErr, wantErrors: []error{hostErr}},
		{name: "joined host and relay uncertainty remains an error", stopErr: errors.Join(hostErr, relayStopErr), wantErrors: []error{hostErr, relayErr}},
		{name: "wrapped relay is not classified as relay only", stopErr: fmt.Errorf("cleanup uncertain: %w", relayStopErr), wantErrors: []error{relayErr}},
		{name: "joined relay is not classified as relay only", stopErr: errors.Join(relayStopErr), wantErrors: []error{relayErr}},
		{name: "VM uncertainty remains an error", downErr: vmErr, wantErrors: []error{vmErr}},
		{name: "relay and VM uncertainty both remain errors", stopErr: relayStopErr, downErr: vmErr, wantErrors: []error{relayErr, vmErr}},
		{name: "host and VM uncertainty both remain errors", stopErr: hostErr, downErr: vmErr, wantErrors: []error{hostErr, vmErr}},
		{name: "joined host relay and VM uncertainty all remain errors", stopErr: errors.Join(hostErr, relayStopErr), downErr: vmErr, wantErrors: []error{hostErr, relayErr, vmErr}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var calls, warnings []string
			err := stopHeadlessExecutionAndVM(ctx, func(got context.Context) error {
				require.Same(t, ctx, got)
				calls = append(calls, "stop")
				return tc.stopErr
			}, func(got context.Context) error {
				require.Same(t, ctx, got)
				calls = append(calls, "down")
				return tc.downErr
			}, func(format string, args ...any) {
				require.Equal(t, []string{"stop", "down"}, calls, "warning must follow VM teardown")
				warnings = append(warnings, fmt.Sprintf(format, args...))
			})
			require.Equal(t, []string{"stop", "down"}, calls, "headless shutdown must attempt Down even after host cleanup failure")
			if len(tc.wantErrors) == 0 {
				require.NoError(t, err)
			}
			for _, want := range tc.wantErrors {
				require.ErrorIs(t, err, want)
			}
			if tc.wantWarning {
				require.Len(t, warnings, 1)
				require.Contains(t, warnings[0], "stopped VM")
				require.Contains(t, warnings[0], relayErr.Error())
			} else {
				require.Empty(t, warnings)
			}
		})
	}
}
