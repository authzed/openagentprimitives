//go:build darwin && arm64 && cgo && !desktopvm

package vz

import "os/exec"

func observeSupervisorSpawn(*exec.Cmd, launch) {}
