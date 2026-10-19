//go:build !windows

package platform

import (
	"errors"
	"fmt"
)

// ReadDiskTimes reports errors.ErrUnsupported on this platform; a caller
// treats the disk as idle.
func ReadDiskTimes(string) (DiskTimes, error) {
	return DiskTimes{}, fmt.Errorf("platform: disk readings are built for Windows only: %w", errors.ErrUnsupported)
}
