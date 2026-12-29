//go:build !darwin || !arm64 || !cgo

package vz

import (
	"context"
	"fmt"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"io"
)

type Provider struct{}

func unsupported() error {
	return fmt.Errorf("isolated Desktop VM provider requires Apple Silicon macOS and cgo")
}
func New(Config) (*Provider, error)   { return nil, unsupported() }
func RunProcess(string, string) error { return unsupported() }
func (*Provider) Open(context.Context, desktopvm.WorkerSpec) (desktopvm.SupervisorClient, error) {
	return nil, unsupported()
}
func (*Provider) Reap(context.Context, desktopvm.Ownership) error    { return unsupported() }
func (*Provider) Cleanup(context.Context, desktopvm.Ownership) error { return unsupported() }
func (*Provider) Guest(context.Context, desktopvm.Ownership) (io.ReadWriteCloser, error) {
	return nil, unsupported()
}
