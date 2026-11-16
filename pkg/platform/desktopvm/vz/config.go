// Package vz provides disposable, offline Apple Virtualization guests.
package vz

import "time"

// Image is trusted host configuration, never an experiment-controlled path.
// SHA256 pins the complete cold raw disk, including partition/boot metadata.
type Image struct{ Path, SHA256 string }

// Config is supplied by trusted Desktop host configuration. VsockPort names the
// single prebound guest protocol endpoint, never a generic forwarding port.
type Config struct {
	WorkerPath string
	Image      Image
	VsockPort  uint32
}

// LeaseUpdate is an authenticated private supervisor/helper IPC value.
type LeaseUpdate struct {
	Boot     string
	Deadline time.Duration
	Sequence uint64
}
