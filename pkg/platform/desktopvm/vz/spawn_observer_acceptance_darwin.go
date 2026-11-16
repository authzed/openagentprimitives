//go:build darwin && arm64 && cgo && desktopvm

package vz

import "os/exec"

// Only package tests install this observer. It is not an RPC or configuration
// surface, and production builds compile an unconditional no-op instead.
var supervisorSpawnObserver func(*exec.Cmd, launch)

func observeSupervisorSpawn(cmd *exec.Cmd, l launch) {
	if supervisorSpawnObserver != nil {
		supervisorSpawnObserver(cmd, l)
	}
}
