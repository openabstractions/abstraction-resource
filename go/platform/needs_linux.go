//go:build linux

package platform

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// pressureTrigger asks the kernel for an event when tasks stall on memory
// for 150 ms within a 2 s window. A window of whole 2 s is what the kernel
// lets an unprivileged program ask for.
const pressureTrigger = "some 150000 2000000"

// pressureStanding is the share of time, in percent, tasks stalled on
// memory over the last ten seconds at which the need still stands: the
// trigger's own share.
const pressureStanding = 7.5

// pressureFiles are the memory pressure files this program answers: its
// own cgroup's when it runs in one below the root, and the system's.
func pressureFiles() []string {
	var files []string
	if raw, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		for line := range strings.SplitSeq(string(raw), "\n") {
			if path, ok := strings.CutPrefix(line, "0::"); ok && path != "/" && path != "" {
				files = append(files, filepath.Join("/sys/fs/cgroup", path, "memory.pressure"))
			}
		}
	}
	return append(files, "/proc/pressure/memory")
}

// WatchMemoryPressure follows the kernel's memory pressure stall
// information through a trigger on each pressure file, waiting in poll.
// A kernel without it answers errNoNotice.
func WatchMemoryPressure() (*Notice, error) {
	var fds []int
	var paths []string
	var refusals []error
	for _, path := range pressureFiles() {
		fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			refusals = append(refusals, fmt.Errorf("%s: %w", path, err))
			continue
		}
		if _, err := unix.Write(fd, append([]byte(pressureTrigger), 0)); err != nil {
			unix.Close(fd)
			refusals = append(refusals, fmt.Errorf("%s: %w", path, err))
			continue
		}
		fds, paths = append(fds, fd), append(paths, path)
	}
	if len(fds) == 0 {
		return nil, fmt.Errorf("%w: %v", errNoNotice, errors.Join(refusals...))
	}
	var wake [2]int
	if err := unix.Pipe2(wake[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		for _, fd := range fds {
			unix.Close(fd)
		}
		return nil, fmt.Errorf("pipe: %w", err)
	}
	events := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		polls := make([]unix.PollFd, 0, len(fds)+1)
		for _, fd := range fds {
			polls = append(polls, unix.PollFd{Fd: int32(fd), Events: unix.POLLPRI})
		}
		polls = append(polls, unix.PollFd{Fd: int32(wake[0]), Events: unix.POLLIN})
		for {
			if _, err := unix.Poll(polls, -1); err != nil {
				if errors.Is(err, unix.EINTR) {
					continue
				}
				return
			}
			if polls[len(polls)-1].Revents != 0 {
				return
			}
			for i := range polls[:len(polls)-1] {
				switch {
				case polls[i].Revents&unix.POLLERR != 0:
					// The cgroup went away: its file answers no more.
					polls[i].Fd = -1
				case polls[i].Revents&unix.POLLPRI != 0:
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
		for _, path := range paths {
			if stalled(path) >= pressureStanding {
				return true
			}
		}
		return false
	}, Stop: func() {
		once.Do(func() {
			close(stopped)
			//unchecked: a full pipe already wakes the poll
			unix.Write(wake[1], []byte{0})
			<-done
			for _, fd := range append(fds, wake[0], wake[1]) {
				unix.Close(fd)
			}
		})
	}}, nil
}

// stalled is the "some avg10" share of a pressure file, zero when it cannot
// be read.
func stalled(path string) float64 {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	lines := bufio.NewScanner(bytes.NewReader(raw))
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) < 2 || fields[0] != "some" {
			continue
		}
		if value, ok := strings.CutPrefix(fields[1], "avg10="); ok {
			share, _ := strconv.ParseFloat(value, 64)
			return share
		}
	}
	return 0
}

// platformProfile is the kernel's platform power profile. The desktop's
// power saver (power-profiles-daemon, tuned) writes it, and the kernel
// notifies pollers of each change.
var platformProfile = "/sys/firmware/acpi/platform_profile"

// savingProfiles are the platform profiles of the person's power saving:
// power-profiles-daemon writes low-power, or quiet where the firmware has
// no low-power.
var savingProfiles = []string{"low-power", "quiet"}

// WatchPowerSaving follows the kernel's platform profile, waiting in poll:
// C receives a value each time the profile turns to power saving. A machine
// already saving reports it once at the start. A machine without the
// profile answers errNoNotice.
func WatchPowerSaving() (*Notice, error) {
	fd, err := unix.Open(platformProfile, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", errNoNotice, platformProfile, err)
	}
	var wake [2]int
	if err := unix.Pipe2(wake[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("pipe: %w", err)
	}
	var mu sync.Mutex
	saving := profileSaving(fd)
	events := make(chan struct{}, 1)
	if saving {
		send(events)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		polls := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLPRI | unix.POLLERR}, {Fd: int32(wake[0]), Events: unix.POLLIN}}
		for {
			if _, err := unix.Poll(polls, -1); err != nil {
				if errors.Is(err, unix.EINTR) {
					continue
				}
				return
			}
			if polls[1].Revents != 0 {
				return
			}
			if polls[0].Revents&(unix.POLLPRI|unix.POLLERR) == 0 {
				continue
			}
			now := profileSaving(fd)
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
			//unchecked: a full pipe already wakes the poll
			unix.Write(wake[1], []byte{0})
			<-done
			for _, f := range []int{fd, wake[0], wake[1]} {
				unix.Close(f)
			}
		})
	}}, nil
}

// profileSaving reads the platform profile from its start, which also
// rearms the kernel's notice, and reports whether it is power saving.
func profileSaving(fd int) bool {
	buf := make([]byte, 64)
	n, err := unix.Pread(fd, buf, 0)
	if err != nil || n <= 0 {
		return false
	}
	return slices.Contains(savingProfiles, strings.TrimSpace(string(buf[:n])))
}
