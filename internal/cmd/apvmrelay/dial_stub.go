//go:build !linux

package main

import (
	"context"
	"fmt"
	"io"
)

func dialHost(context.Context) (io.ReadWriteCloser, error) {
	return nil, fmt.Errorf("apvmrelay requires the Linux persistent cluster VM")
}
