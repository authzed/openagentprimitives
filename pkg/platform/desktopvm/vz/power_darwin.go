//go:build darwin && arm64 && cgo

package vz

/*
#cgo LDFLAGS: -framework IOKit -framework CoreFoundation
#include <CoreFoundation/CoreFoundation.h>
#include <IOKit/pwr_mgt/IOPMLib.h>
#include <IOKit/IOMessage.h>
#include <stdlib.h>
extern int apVMStopForPower(uintptr_t, unsigned int);
extern void apVMPowerReceived(uintptr_t, unsigned int);
extern void apVMPowerACKRequested(uintptr_t, unsigned int);
extern void apVMPowerACKReturned(uintptr_t, unsigned int, int);
extern void apVMPowerError(uintptr_t, int);
struct ap_power { io_connect_t root; IONotificationPortRef port; io_object_t notifier; uintptr_t handle; };
static void ap_allow_power(struct ap_power *p,natural_t kind,void *argument){
 apVMPowerACKRequested(p->handle,kind);
 IOReturn code=IOAllowPowerChange(p->root,(intptr_t)argument);
 apVMPowerACKReturned(p->handle,kind,(int)code);
 if(code!=kIOReturnSuccess)apVMPowerError(p->handle,(int)code);
}
static void ap_power_callback(void *ref, io_service_t service, natural_t kind, void *argument) {
 struct ap_power *p=ref;
 apVMPowerReceived(p->handle,kind);
 if(kind==kIOMessageCanSystemSleep) { ap_allow_power(p,kind,argument); return; }
 if(kind==kIOMessageSystemWillSleep) {
  if(apVMStopForPower(p->handle,kind)) ap_allow_power(p,kind,argument);
  // Unconfirmed destruction never receives our affirmative sleep ACK.
 }
 if(kind==kIOMessageSystemHasPoweredOn) apVMStopForPower(p->handle,kind);
}
static struct ap_power *ap_power_register(uintptr_t handle) {
 struct ap_power *p=calloc(1,sizeof(*p));if(!p)return NULL;p->handle=handle;
 p->root=IORegisterForSystemPower(p,&p->port,ap_power_callback,&p->notifier);
 if(!p->root){free(p);return NULL;}
 CFRunLoopAddSource(CFRunLoopGetCurrent(),IONotificationPortGetRunLoopSource(p->port),kCFRunLoopCommonModes);
 return p;
}
*/
import "C"
import (
	"context"
	"fmt"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"log/slog"
	"runtime"
	"runtime/cgo"
)

func stopForPower(s *desktopvm.Supervisor) error {
	s.Revoke(0)
	ctx, cancel := context.WithTimeout(context.Background(), desktopvm.StopAllowance)
	defer cancel()
	return s.Await(ctx)
}

//export apVMStopForPower
func apVMStopForPower(handle C.uintptr_t, kind C.uint) C.int {
	w := cgo.Handle(handle).Value().(*powerWatch)
	if e := w.stop(uint32(kind)); e != nil {
		slog.Error("host sleep physical termination uncertain", "error", e)
		return 0
	}
	return 1
}

//export apVMPowerError
func apVMPowerError(handle C.uintptr_t, code C.int) {
	w := cgo.Handle(handle).Value().(*powerWatch)
	w.s.Revoke(0)
	slog.Error("native power acknowledgement failed", "code", int(code))
}

//export apVMPowerReceived
func apVMPowerReceived(handle C.uintptr_t, kind C.uint) {
	cgo.Handle(handle).Value().(*powerWatch).received(uint32(kind))
}

//export apVMPowerACKRequested
func apVMPowerACKRequested(handle C.uintptr_t, kind C.uint) {
	cgo.Handle(handle).Value().(*powerWatch).ackRequested(uint32(kind))
}

//export apVMPowerACKReturned
func apVMPowerACKReturned(handle C.uintptr_t, kind C.uint, code C.int) {
	cgo.Handle(handle).Value().(*powerWatch).ackReturned(uint32(kind), int32(code))
}

func watchPower(s *desktopvm.Supervisor, clock hostClock) (*powerWatch, error) {
	w := &powerWatch{s: s, now: clock.Now}
	ready := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		handle := cgo.NewHandle(w)
		if C.ap_power_register(C.uintptr_t(handle)) == nil {
			handle.Delete()
			ready <- fmt.Errorf("cannot register independent host sleep protection")
			return
		}
		ready <- nil
		C.CFRunLoopRun()
		// An unexpected notification-loop exit is terminal. Keep the callback handle
		// alive until process cleanup, including while uncertain recovery continues.
		s.Revoke(0)
		slog.Error("native power notification loop exited; invocation revoked")
		select {}
	}()
	if err := <-ready; err != nil {
		return nil, err
	}
	return w, nil
}

const (
	powerCanSystemSleep     = uint32(C.kIOMessageCanSystemSleep)
	powerSystemWillSleep    = uint32(C.kIOMessageSystemWillSleep)
	powerSystemHasPoweredOn = uint32(C.kIOMessageSystemHasPoweredOn)
)
