//go:build darwin && arm64 && cgo

package vz

/*
#include <libproc.h>
#include <errno.h>
#include <mach/mach_time.h>
#include <stdint.h>
#include <dlfcn.h>
// XNU proc_info_private.h documents this 56-byte ABI and flavor 17.
// https://github.com/apple-oss-distributions/xnu/blob/main/bsd/sys/proc_info_private.h
struct ap_unique { uint8_t uuid[16]; uint64_t id,parent; int32_t version,parentversion; uint64_t reserved[2]; };
_Static_assert(sizeof(struct ap_unique)==56,"process identity ABI");
static int ap_identity(int pid, struct ap_unique *u, struct proc_bsdinfo *b, char *path) {
 if(proc_pidinfo(pid,17,0,u,sizeof(*u))!=sizeof(*u)) return errno ? errno : EIO;
 if(proc_pidinfo(pid,PROC_PIDTBSDINFO,0,b,sizeof(*b))!=sizeof(*b)) return errno ? errno : EIO;
 audit_token_t token={{0}}; token.val[5]=pid;token.val[7]=u->version;
 if(proc_pidpath_audittoken(&token,path,PROC_PIDPATHINFO_MAXSIZE)<=0)return errno ? errno : EIO;
 return 0;
}
static int ap_signal(int pid, unsigned int version, int sig) {
 audit_token_t token={{0}};token.val[5]=pid;token.val[7]=version;
 typedef int (*signal_fn)(audit_token_t *,int);
 signal_fn fn=(signal_fn)dlsym(RTLD_DEFAULT,"proc_signal_with_audittoken");
 if(!fn)return ENOTSUP;
 return fn(&token,sig);
}
static int ap_signal_supported(void){return dlsym(RTLD_DEFAULT,"proc_signal_with_audittoken")!=NULL;}
static uint64_t ap_monotonic(void) {
 mach_timebase_info_data_t info; mach_timebase_info(&info);
 return (uint64_t)(((__uint128_t)mach_continuous_time()*info.numer)/info.denom);
}
*/
import "C"
import (
	"errors"
	"fmt"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"golang.org/x/sys/unix"
	"strings"
	"syscall"
	"time"
)

type processID = ProcessIdentity

// ProcessIdentity includes a kernel-checked birth version, never merely a PID.
type ProcessIdentity struct {
	PID                               int
	Version                           uint32
	Unique, StartSeconds, StartMicros uint64
	Executable, Boot                  string
}
type hostClock struct{ Boot string }

func newHostClock() (hostClock, error) {
	if C.ap_signal_supported() == 0 {
		return hostClock{}, fmt.Errorf("identity-bound process signaling is unsupported on this macOS")
	}
	b, e := unix.Sysctl("kern.bootsessionuuid")
	if e != nil || b == "" {
		return hostClock{}, fmt.Errorf("boot identity unavailable: %w", e)
	}
	return hostClock{b}, nil
}
func (hostClock) Now() executionlease.ClockReading {
	return executionlease.ClockReading{Wall: time.Now().Round(0), Monotonic: time.Duration(C.ap_monotonic())}
}
func processIdentity(pid int) (processID, error) {
	c, e := newHostClock()
	if e != nil {
		return processID{}, e
	}
	var u C.struct_ap_unique
	var b C.struct_proc_bsdinfo
	var path [C.PROC_PIDPATHINFO_MAXSIZE]C.char
	if code := C.ap_identity(C.int(pid), &u, &b, &path[0]); code != 0 {
		return processID{}, syscall.Errno(code)
	}
	return processID{PID: pid, Version: uint32(u.version), Unique: uint64(u.id), StartSeconds: uint64(b.pbi_start_tvsec), StartMicros: uint64(b.pbi_start_tvusec), Executable: C.GoString(&path[0]), Boot: c.Boot}, nil
}
func signalIdentity(id processID, sig syscall.Signal) error {
	current, e := processIdentity(id.PID)
	if errors.Is(e, syscall.ESRCH) {
		return nil
	}
	if e != nil {
		return e
	}
	if current != id {
		return fmt.Errorf("process identity mismatch; refusing PID reuse")
	}
	// The kernel compares pidversion atomically with signaling, closing the check/kill race.
	if code := C.ap_signal(C.int(id.PID), C.uint(id.Version), C.int(sig)); code != 0 && syscall.Errno(code) != syscall.ESRCH {
		return syscall.Errno(code)
	}
	return nil
}
func identityAbsent(id processID) (bool, error) {
	got, e := processIdentity(id.PID)
	if errors.Is(e, syscall.ESRCH) {
		return true, nil
	}
	if e != nil {
		return false, e
	}
	if got != id {
		return false, fmt.Errorf("PID reused while confirming physical absence")
	}
	return false, nil
}
func validatePhysicalFiles(files []string, disk, efi string) error {
	haveDisk, haveEFI := false, false
	for _, f := range files {
		for _, marker := range []string{"Docker.raw", "Docker.app", "com.docker"} {
			if strings.Contains(f, marker) {
				return fmt.Errorf("Docker identity excluded")
			}
		}
		f = strings.TrimSuffix(f, " (deleted)")
		haveDisk = haveDisk || f == disk
		haveEFI = haveEFI || f == efi
	}
	if !haveDisk || !haveEFI {
		return fmt.Errorf("physical identity does not hold private disk and EFI")
	}
	return nil
}

// Once both private paths have anchored a persisted birth identity, descriptor
// closure cannot transfer that process to another domain. Still reject Docker
// markers on every available live file-table observation.
func validateAcknowledgedFiles(files []string) error {
	for _, f := range files {
		for _, marker := range []string{"Docker.raw", "Docker.app", "com.docker"} {
			if strings.Contains(f, marker) {
				return fmt.Errorf("Docker identity excluded")
			}
		}
	}
	return nil
}

// physicalCandidate first intersects the exact disk and EFI holders. A trusted
// read-only image inspector can hold a disk in Docker without owning the VM.
// Docker exclusion still fails closed for any candidate holding both paths.
func physicalCandidate(files []string, disk, efi string) (bool, error) {
	haveDisk, haveEFI := false, false
	for _, file := range files {
		file = strings.TrimSuffix(file, " (deleted)")
		haveDisk = haveDisk || file == disk
		haveEFI = haveEFI || file == efi
	}
	if !haveDisk || !haveEFI {
		return false, nil
	}
	if err := validatePhysicalFiles(files, disk, efi); err != nil {
		return false, err
	}
	return true, nil
}
