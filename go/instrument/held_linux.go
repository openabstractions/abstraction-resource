package instrument

import (
	"errors"

	"golang.org/x/sys/unix"
)

// HeldProcess is one verified process occurrence held by its pidfd.
type HeldProcess struct{ fd int }

func holdProcess(pid int, startID string) (*HeldProcess, error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil, ErrProcessGone
	}
	if err != nil {
		return nil, err
	}
	held := &HeldProcess{fd: fd}
	// The pidfd names the process pid named when it was opened; the start
	// identity read after it proves that process is the one bound.
	if info, err := InspectProcess(pid); err != nil || info.StartID != startID {
		return nil, errors.Join(ErrProcessGone, held.Close())
	}
	return held, nil
}

// DuplicateExitHandle is an independently owned pidfd for the held process
// (watch.ProcessExitHandle).
func (p *HeldProcess) DuplicateExitHandle() (uintptr, func() error, error) {
	fd, err := unix.FcntlInt(uintptr(p.fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return 0, nil, err
	}
	return uintptr(fd), func() error { return unix.Close(fd) }, nil
}

// Close releases the held pidfd.
func (p *HeldProcess) Close() error { return unix.Close(p.fd) }
