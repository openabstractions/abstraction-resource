package instrument

import "errors"

// ErrProcessGone is a process that has already exited, or whose PID now
// names a later process than the start identity given.
var ErrProcessGone = errors.New("the process has exited")

// HoldProcess opens process pid, started as startID (the ProcessInfo.StartID
// InspectProcess reads), and holds that occurrence: a process handle on
// Windows and a pidfd on Linux. The held process is the pin watch.Exits
// (WATCH-E1) duplicates to wait on its exit. Where no handle exists it holds
// nothing, and watch.Exits declares None. A process that is gone, or a PID
// that names another start, is ErrProcessGone. The caller closes it.
func HoldProcess(pid int, startID string) (*HeldProcess, error) {
	if pid <= 0 || startID == "" {
		return nil, errors.New("a process id and start identity are required")
	}
	return holdProcess(pid, startID)
}
