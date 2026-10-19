//go:build !windows && !linux

package instrument

// HeldProcess holds no handle on this platform; watch.Exits declares None
// for it and a bound lease stays on its clock.
type HeldProcess struct{}

func holdProcess(int, string) (*HeldProcess, error) { return &HeldProcess{}, nil }

// DuplicateExitHandle reports no native exit handle.
func (*HeldProcess) DuplicateExitHandle() (uintptr, func() error, error) { return 0, nil, nil }

// Close releases nothing.
func (*HeldProcess) Close() error { return nil }
