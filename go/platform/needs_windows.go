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

// The system's own needs for memory a resident holds. Both watchers wait
// on the operating system's notice and run no timer.

var (
	createMemoryResourceNotification = windows.NewLazySystemDLL("kernel32.dll").NewProc("CreateMemoryResourceNotification")
	queryMemoryResourceNotification  = windows.NewLazySystemDLL("kernel32.dll").NewProc("QueryMemoryResourceNotification")
	powerRegisterEffectiveMode       = powrprof.NewProc("PowerRegisterForEffectivePowerModeNotifications")
	powerUnregisterEffectiveMode     = powrprof.NewProc("PowerUnregisterFromEffectivePowerModeNotifications")
	powerModeCallbackOnce            sync.Once
	powerModeCallbackProc            uintptr
	powerModeSinks                   sync.Mutex
	powerModeNextSink                uintptr
	powerModeWatchers                = map[uintptr]*powerModeWatcher{}
)

const (
	lowMemoryResourceNotification  = 0
	highMemoryResourceNotification = 1
	// effectivePowerModeV2 is EFFECTIVE_POWER_MODE_V2; the mode
	// EffectivePowerModeBatterySaver (0) is the person's power-saving mode.
	effectivePowerModeV2           = 2
	effectivePowerModeBatterySaver = 0
)

// WatchMemoryPressure follows the operating system's low physical memory
// notice. After a notice it waits for memory to be plentiful again before
// the next.
func WatchMemoryPressure() (*Notice, error) {
	low, _, err := createMemoryResourceNotification.Call(lowMemoryResourceNotification)
	if low == 0 {
		return nil, fmt.Errorf("CreateMemoryResourceNotification: %w", err)
	}
	high, _, err := createMemoryResourceNotification.Call(highMemoryResourceNotification)
	if high == 0 {
		windows.CloseHandle(windows.Handle(low))
		return nil, fmt.Errorf("CreateMemoryResourceNotification: %w", err)
	}
	stop, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(windows.Handle(low))
		windows.CloseHandle(windows.Handle(high))
		return nil, fmt.Errorf("CreateEvent: %w", err)
	}
	// open guards the low handle Standing queries against its close.
	var open sync.RWMutex
	closed := false
	events := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if !waitNotice(windows.Handle(low), stop) {
				return
			}
			send(events)
			if !waitNotice(windows.Handle(high), stop) {
				return
			}
		}
	}()
	standing := func() bool {
		open.RLock()
		defer open.RUnlock()
		var state int32
		if closed {
			return false
		}
		ok, _, _ := queryMemoryResourceNotification.Call(low, uintptr(unsafe.Pointer(&state)))
		return ok != 0 && state != 0
	}
	var once sync.Once
	return &Notice{C: events, Standing: standing, Stop: func() {
		once.Do(func() {
			windows.SetEvent(stop)
			<-done
			open.Lock()
			closed = true
			windows.CloseHandle(windows.Handle(low))
			windows.CloseHandle(windows.Handle(high))
			open.Unlock()
			windows.CloseHandle(stop)
		})
	}}, nil
}

// waitNotice blocks until notice is signalled, true, or stop is, false.
func waitNotice(notice, stop windows.Handle) bool {
	which, err := windows.WaitForMultipleObjects([]windows.Handle{notice, stop}, false, windows.INFINITE)
	return err == nil && which == windows.WAIT_OBJECT_0
}

type powerModeWatcher struct {
	events chan struct{}
	saving bool
}

func powerModeCallback() uintptr {
	powerModeCallbackOnce.Do(func() {
		powerModeCallbackProc = syscall.NewCallback(func(mode uintptr, context uintptr) uintptr {
			powerModeSinks.Lock()
			defer powerModeSinks.Unlock()
			w := powerModeWatchers[context]
			if w == nil {
				return 0
			}
			saving := mode == effectivePowerModeBatterySaver
			if saving && !w.saving {
				send(w.events)
			}
			w.saving = saving
			return 0
		})
	})
	return powerModeCallbackProc
}

// WatchPowerSaving follows the operating system's power-saving mode: C
// receives a value each time the person turns it on. A machine already in
// that mode reports it once at the start.
func WatchPowerSaving() (*Notice, error) {
	if err := powerRegisterEffectiveMode.Find(); err != nil {
		return nil, fmt.Errorf("%w: %v", errNoNotice, err)
	}
	w := &powerModeWatcher{events: make(chan struct{}, 1)}
	powerModeSinks.Lock()
	powerModeNextSink++
	id := powerModeNextSink
	powerModeWatchers[id] = w
	powerModeSinks.Unlock()
	var handle uintptr
	status, _, _ := powerRegisterEffectiveMode.Call(effectivePowerModeV2, powerModeCallback(), id, uintptr(unsafe.Pointer(&handle)))
	if status != 0 {
		powerModeSinks.Lock()
		delete(powerModeWatchers, id)
		powerModeSinks.Unlock()
		return nil, fmt.Errorf("PowerRegisterForEffectivePowerModeNotifications: 0x%x", status)
	}
	standing := func() bool {
		powerModeSinks.Lock()
		defer powerModeSinks.Unlock()
		return powerModeWatchers[id] != nil && w.saving
	}
	var once sync.Once
	return &Notice{C: w.events, Standing: standing, Stop: func() {
		once.Do(func() {
			powerUnregisterEffectiveMode.Call(handle)
			powerModeSinks.Lock()
			delete(powerModeWatchers, id)
			powerModeSinks.Unlock()
			runtime.KeepAlive(w)
		})
	}}, nil
}
