//go:build windows

package platform

import (
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	powrprof                                 = windows.NewLazySystemDLL("powrprof.dll")
	powerRegisterSuspendResumeNotification   = powrprof.NewProc("PowerRegisterSuspendResumeNotification")
	powerUnregisterSuspendResumeNotification = powrprof.NewProc("PowerUnregisterSuspendResumeNotification")
	resumeCallbackOnce                       sync.Once
	resumeCallbackProc                       uintptr
	resumeSinks                              sync.Mutex
	resumeNextSink                           uintptr
	resumeWatchers                           = map[uintptr]chan struct{}{}
)

const (
	deviceNotifyCallback = 2
	// Windows sends this once at every resume. PBT_APMRESUMESUSPEND follows
	// only when a person returns, which can be hours later.
	pbtApmResumeAutomatic = 0x0012
)

type deviceNotifySubscribeParameters struct {
	Callback uintptr
	Context  uintptr
}

func resumeCallback() uintptr {
	resumeCallbackOnce.Do(func() {
		resumeCallbackProc = syscall.NewCallback(func(_ uintptr, kind uint32, _ uintptr) uintptr {
			if kind == pbtApmResumeAutomatic {
				resumeSinks.Lock()
				for _, sink := range resumeWatchers {
					select {
					case sink <- struct{}{}:
					default:
					}
				}
				resumeSinks.Unlock()
			}
			return 0
		})
	})
	return resumeCallbackProc
}

// WatchResume returns a channel that receives one value when the computer
// resumes from sleep, and a stop function that unregisters the notification.
// It uses one suspend/resume notification, so an idle process runs no timer.
func WatchResume() (<-chan struct{}, func(), error) {
	events := make(chan struct{}, 1)
	resumeSinks.Lock()
	resumeNextSink++
	id := resumeNextSink
	resumeWatchers[id] = events
	resumeSinks.Unlock()
	params := &deviceNotifySubscribeParameters{Callback: resumeCallback(), Context: id}
	var handle uintptr
	status, _, _ := powerRegisterSuspendResumeNotification.Call(deviceNotifyCallback,
		uintptr(unsafe.Pointer(params)), uintptr(unsafe.Pointer(&handle)))
	if status != 0 {
		resumeSinks.Lock()
		delete(resumeWatchers, id)
		resumeSinks.Unlock()
		return nil, func() {}, fmt.Errorf("PowerRegisterSuspendResumeNotification: %w", syscall.Errno(status))
	}
	var once sync.Once
	return events, func() {
		once.Do(func() {
			powerUnregisterSuspendResumeNotification.Call(handle)
			resumeSinks.Lock()
			delete(resumeWatchers, id)
			resumeSinks.Unlock()
			runtime.KeepAlive(params)
		})
	}, nil
}
