//go:build !linux

package main

import (
	"errors"
	"os"
)

func openSerialTransport(string) (*os.File, error) {
	return nil, errors.New("guest serial transport requires Linux")
}
