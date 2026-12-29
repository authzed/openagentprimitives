package main

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestWorkerRejectsPublicCommandExecution(t *testing.T) {
	for _, args := range [][]string{nil, {"--role", "exec", "--launch", "/unused"}, {"--role", "helper", "/bin/sh"}, {"--role", "recovery"}} {
		require.Error(t, run(args))
	}
}
