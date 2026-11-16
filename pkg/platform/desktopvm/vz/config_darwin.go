//go:build darwin && arm64 && cgo

package vz

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"

	apple "github.com/Code-Hex/vz/v3"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm/diskimage"
	"golang.org/x/sys/unix"
)

type configuration struct {
	VM                                      *apple.VirtualMachineConfiguration
	Disk, EFI                               string
	Shares                                  []apple.DirectorySharingDeviceConfiguration
	consoleRead, consoleWrite, consoleInput *os.File
}

func prepareConfiguration(image Image, dir string, r desktopvm.Resources) (*configuration, error) {
	return prepareConfigurationObserved(image, dir, r, nil)
}

func prepareConfigurationObserved(image Image, dir string, r desktopvm.Resources, observation *hostStartupObservation) (_ *configuration, err error) {
	prepare := observation.begin(HostPhasePrepare)
	defer func() { prepare.finish(err, "") }()
	if r.CPUs < 1 || r.MemoryBytes < 512<<20 || r.DiskBytes <= 0 {
		return nil, fmt.Errorf("invalid VM resource ceilings")
	}
	if !filepath.IsAbs(image.Path) || !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("absolute private paths required")
	}
	expected, err := hex.DecodeString(image.SHA256)
	if err != nil || len(expected) != sha256.Size {
		return nil, fmt.Errorf("invalid image digest")
	}
	source, err := os.OpenFile(image.Path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer closeLogged(source)
	st, err := source.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() < 0 || st.Size() == math.MaxInt64 || st.Size() > r.DiskBytes {
		return nil, fmt.Errorf("image exceeds disk ceiling or is not regular")
	}
	c := &configuration{Disk: filepath.Join(dir, "disk.raw"), EFI: filepath.Join(dir, "efi.vars")}
	active := observation.begin(HostPhaseDiskMaterialize)
	defer func() { active.finish(err, "") }()
	disk, method, err := diskimage.Create(source, c.Disk, r.DiskBytes, diskimage.PreferClone)
	active.finish(err, method)
	if err != nil {
		return nil, err
	}
	if err = validateMaterializedDisk(disk, st.Size(), r.DiskBytes, image.SHA256, observation); err != nil {
		return nil, err
	}
	active = observation.begin(HostPhaseFreshEFI)
	// EFI must be fresh; never reopen an existing store, resume or restore state.
	if _, err := os.Lstat(c.EFI); !os.IsNotExist(err) {
		return nil, fmt.Errorf("EFI path already exists or is inaccessible")
	}
	store, err := apple.NewEFIVariableStore(c.EFI, apple.WithCreatingEFIVariableStore())
	if err != nil {
		return nil, err
	}
	loader, err := apple.NewEFIBootLoader(apple.WithEFIVariableStore(store))
	if err != nil {
		return nil, err
	}
	active.finish(nil, "")
	active = observation.begin(HostPhaseConfigurationAssembly)
	c.VM, err = apple.NewVirtualMachineConfiguration(loader, uint(r.CPUs), uint64(r.MemoryBytes))
	if err != nil {
		return nil, err
	}
	att, err := apple.NewDiskImageStorageDeviceAttachment(c.Disk, false)
	if err != nil {
		return nil, err
	}
	blk, err := apple.NewVirtioBlockDeviceConfiguration(att)
	if err != nil {
		return nil, err
	}
	c.VM.SetStorageDevicesVirtualMachineConfiguration([]apple.StorageDeviceConfiguration{blk})
	c.VM.SetNetworkDevicesVirtualMachineConfiguration(nil)
	c.VM.SetDirectorySharingDevicesVirtualMachineConfiguration(c.Shares)
	sock, err := apple.NewVirtioSocketDeviceConfiguration()
	if err != nil {
		return nil, err
	}
	c.VM.SetSocketDevicesVirtualMachineConfiguration([]apple.SocketDeviceConfiguration{sock})
	entropy, err := apple.NewVirtioEntropyDeviceConfiguration()
	if err != nil {
		return nil, err
	}
	c.VM.SetEntropyDevicesVirtualMachineConfiguration([]*apple.VirtioEntropyDeviceConfiguration{entropy})
	identifier, err := apple.NewGenericMachineIdentifier()
	if err != nil {
		return nil, err
	}
	platform, err := apple.NewGenericPlatformConfiguration(apple.WithGenericMachineIdentifier(identifier))
	if err != nil {
		return nil, err
	}
	c.VM.SetPlatformVirtualMachineConfiguration(platform)
	c.consoleRead, c.consoleWrite, err = boundedConsole(dir)
	if err != nil {
		return nil, err
	}
	c.consoleInput, err = os.Open(os.DevNull)
	if err != nil {
		return nil, err
	}
	serial, err := apple.NewFileHandleSerialPortAttachment(c.consoleInput, c.consoleWrite)
	if err != nil {
		return nil, err
	}
	serialConfig, err := apple.NewVirtioConsoleDeviceSerialPortConfiguration(serial)
	if err != nil {
		return nil, err
	}
	c.VM.SetSerialPortsVirtualMachineConfiguration([]*apple.VirtioConsoleDeviceSerialPortConfiguration{serialConfig})
	return c, nil
}

// materializedDisk keeps disk ownership in the caller and permits pure tests of
// read/sync/close failures without invoking native configuration construction.
type materializedDisk interface {
	io.ReaderAt
	Sync() error
	Close() error
}

func validateMaterializedDisk(disk materializedDisk, size, ceiling int64, digest string, observation *hostStartupObservation) error {
	h := sha256.New()
	// Validate the materialized bytes, including clones, before attachment.
	// The initial source size was checked above, so plus-one arithmetic is
	// safe and validation reads stay within the caller ceiling plus one.
	active := observation.begin(HostPhaseImageHashRead)
	n, hashErr := io.Copy(h, io.NewSectionReader(disk, 0, size+1))
	active.finish(hashErr, "")
	active = observation.begin(HostPhaseDiskSyncClose)
	syncErr := disk.Sync()
	closeErr := disk.Close()
	active.finish(errors.Join(syncErr, closeErr), "")
	err := errors.Join(hashErr, syncErr, closeErr)
	if err != nil {
		return err
	}
	if n != size || n > ceiling || hex.EncodeToString(h.Sum(nil)) != digest {
		return fmt.Errorf("pristine image digest mismatch")
	}
	return nil
}
