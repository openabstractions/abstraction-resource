//go:build darwin

package platform

import (
	"bufio"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// The kernel's memory status filter, the one the system's own memory
// pressure dispatch source waits on, and its pressure levels.
const (
	evfiltMemoryStatus    = -14
	notePressureNormal    = 0x1
	notePressureWarn      = 0x2
	notePressureCritical  = 0x4
	pressureLevelSysctl   = "kern.memorystatus_vm_pressure_level"
	pressureLevelStanding = notePressureWarn
)

// WatchMemoryPressure follows the kernel's memory pressure notice, waiting
// in kevent. C receives a value when pressure reaches the warning level.
func WatchMemoryPressure() (*Notice, error) {
	kq, err := unix.Kqueue()
	if err != nil {
		return nil, fmt.Errorf("kqueue: %w", err)
	}
	changes := []unix.Kevent_t{
		{Ident: 0, Filter: evfiltMemoryStatus, Flags: unix.EV_ADD | unix.EV_CLEAR, Fflags: notePressureNormal | notePressureWarn | notePressureCritical},
		{Ident: 1, Filter: unix.EVFILT_USER, Flags: unix.EV_ADD | unix.EV_CLEAR},
	}
	if _, err := unix.Kevent(kq, changes, nil, nil); err != nil {
		unix.Close(kq)
		return nil, fmt.Errorf("%w: memory status filter: %v", errNoNotice, err)
	}
	events := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		got := make([]unix.Kevent_t, 4)
		for {
			n, err := unix.Kevent(kq, nil, got, nil)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil {
				return
			}
			for _, event := range got[:n] {
				switch {
				case event.Filter == unix.EVFILT_USER:
					return
				case event.Fflags&(notePressureWarn|notePressureCritical) != 0:
					send(events)
				}
			}
		}
	}()
	var once sync.Once
	stopped := make(chan struct{})
	return &Notice{C: events, Standing: func() bool {
		select {
		case <-stopped:
			return false
		default:
		}
		level, err := unix.SysctlUint32(pressureLevelSysctl)
		return err == nil && level >= pressureLevelStanding
	}, Stop: func() {
		once.Do(func() {
			close(stopped)
			//unchecked: triggering an event this program registered on its own queue does not fail
			unix.Kevent(kq, []unix.Kevent_t{{Ident: 1, Filter: unix.EVFILT_USER, Fflags: unix.NOTE_TRIGGER}}, nil, nil)
			<-done
			unix.Close(kq)
		})
	}}, nil
}

// lowPowerKey is the system notification powerd posts when Low Power Mode
// turns on or off; its state is 1 while the mode is on.
const lowPowerKey = "com.apple.system.lowpowermode"

// notifyutil is the system's own notification tool. A child waiting in it
// carries the notifications without a binding to libSystem, the way
// KeepAwake's caffeinate carries the wake request.
const notifyutil = "/usr/bin/notifyutil"

// WatchPowerSaving follows Low Power Mode through the system notification
// powerd posts: C receives a value each time the person turns it on. A Mac
// already in that mode reports it once at the start. The watch waits in a
// notifyutil child and runs no timer.
func WatchPowerSaving() (*Notice, error) {
	saving, err := lowPowerMode()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errNoNotice, err)
	}
	child := exec.Command(notifyutil, "-w", lowPowerKey)
	out, err := child.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := child.Start(); err != nil {
		return nil, fmt.Errorf("%w: %v", errNoNotice, err)
	}
	var mu sync.Mutex
	events := make(chan struct{}, 1)
	if saving {
		send(events)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		lines := bufio.NewScanner(out)
		for lines.Scan() {
			now, err := lowPowerMode()
			if err != nil {
				continue
			}
			mu.Lock()
			started := now && !saving
			saving = now
			mu.Unlock()
			if started {
				send(events)
			}
		}
	}()
	var once sync.Once
	stopped := make(chan struct{})
	return &Notice{C: events, Standing: func() bool {
		select {
		case <-stopped:
			return false
		default:
		}
		mu.Lock()
		defer mu.Unlock()
		return saving
	}, Stop: func() {
		once.Do(func() {
			close(stopped)
			//unchecked: a child that already ended needs no stop
			child.Process.Kill()
			<-done
			//unchecked: the child was stopped on purpose; its exit status says so
			child.Wait()
		})
	}}, nil
}

// lowPowerMode reads Low Power Mode's state from the system notification.
func lowPowerMode() (bool, error) {
	raw, err := exec.Command(notifyutil, "-g", lowPowerKey).Output()
	if err != nil {
		return false, err
	}
	fields := strings.Fields(string(raw))
	if len(fields) != 2 || fields[0] != lowPowerKey {
		return false, fmt.Errorf("notifyutil -g %s answered %q", lowPowerKey, strings.TrimSpace(string(raw)))
	}
	return fields[1] != "0", nil
}
