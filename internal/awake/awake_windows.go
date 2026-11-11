package awake

import (
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32                = windows.NewLazySystemDLL("kernel32.dll")
	powerCreateRequest      = kernel32.NewProc("PowerCreateRequest")
	powerSetRequest         = kernel32.NewProc("PowerSetRequest")
	powerClearRequest       = kernel32.NewProc("PowerClearRequest")
	setThreadExecutionState = kernel32.NewProc("SetThreadExecutionState")
)

const (
	powerRequestContextVersion      = 0
	powerRequestContextSimpleString = 0x1
	powerRequestSystemRequired      = 1
	esContinuous                    = 0x80000000
	esSystemRequired                = 0x00000001
)

// reasonContext is REASON_CONTEXT with a simple reason string.
type reasonContext struct {
	Version uint32
	Flags   uint32
	Reason  *uint16
}

type system struct{}

// Hold takes a system-required power request, which belongs to the process (it goes when the daemon does) and
// shows its reason in `powercfg /requests`. The display may still turn off. Where power requests are missing, a
// thread of its own holds ES_SYSTEM_REQUIRED instead.
func (system) Hold(reason string) (Held, error) {
	if reason == "" {
		reason = "daleq has work running"
	}
	if err := powerCreateRequest.Find(); err == nil {
		text, err := windows.UTF16PtrFromString("daleq: " + reason)
		if err != nil {
			return Held{}, err
		}
		ctx := reasonContext{Version: powerRequestContextVersion, Flags: powerRequestContextSimpleString, Reason: text}
		h, _, cerr := powerCreateRequest.Call(uintptr(unsafe.Pointer(&ctx)))
		runtime.KeepAlive(text)
		if windows.Handle(h) == windows.InvalidHandle || h == 0 {
			return Held{}, fmt.Errorf("PowerCreateRequest: %v", cerr)
		}
		if r, _, serr := powerSetRequest.Call(h, powerRequestSystemRequired); r == 0 {
			windows.CloseHandle(windows.Handle(h))
			return Held{}, fmt.Errorf("PowerSetRequest: %v", serr)
		}
		return Held{Release: func() {
			powerClearRequest.Call(h, powerRequestSystemRequired)
			windows.CloseHandle(windows.Handle(h))
		}}, nil
	}
	return threadHold()
}

// threadHold sets ES_SYSTEM_REQUIRED on a locked thread of its own, which keeps the state until release.
func threadHold() (Held, error) {
	errc := make(chan error, 1)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		runtime.LockOSThread() // never unlocked: the thread exits with the goroutine
		defer close(done)
		if r, _, err := setThreadExecutionState.Call(esContinuous | esSystemRequired); r == 0 {
			errc <- fmt.Errorf("SetThreadExecutionState: %v", err)
			return
		}
		errc <- nil
		<-stop
		setThreadExecutionState.Call(esContinuous)
	}()
	if err := <-errc; err != nil {
		return Held{}, err
	}
	return Held{Release: func() { close(stop); <-done }}, nil
}
