package instrument

import (
	"errors"
	"strconv"

	"golang.org/x/sys/windows"
)

// HeldProcess is one verified process occurrence held by its handle.
type HeldProcess struct{ handle windows.Handle }

func holdProcess(pid int, startID string) (*HeldProcess, error) {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return nil, ErrProcessGone
	}
	if err != nil {
		return nil, err
	}
	held := &HeldProcess{handle: h}
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return nil, errors.Join(err, held.Close())
	}
	if strconv.FormatInt(creation.Nanoseconds(), 10) != startID {
		return nil, errors.Join(ErrProcessGone, held.Close())
	}
	if state, err := windows.WaitForSingleObject(h, 0); err == nil && state == windows.WAIT_OBJECT_0 {
		return nil, errors.Join(ErrProcessGone, held.Close())
	}
	return held, nil
}

// DuplicateExitHandle is an independently owned SYNCHRONIZE handle to the
// held process (watch.ProcessExitHandle).
func (p *HeldProcess) DuplicateExitHandle() (uintptr, func() error, error) {
	self := windows.CurrentProcess()
	var dup windows.Handle
	if err := windows.DuplicateHandle(self, p.handle, self, &dup, windows.SYNCHRONIZE, false, 0); err != nil {
		return 0, nil, err
	}
	return uintptr(dup), func() error { return windows.CloseHandle(dup) }, nil
}

// Close releases the held handle.
func (p *HeldProcess) Close() error { return windows.CloseHandle(p.handle) }
