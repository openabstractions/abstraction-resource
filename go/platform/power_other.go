//go:build !windows

package platform

import (
	"errors"
	"fmt"
)

// errReadings: this platform has no binding for power and core load yet.
var errReadings = fmt.Errorf("platform: power and core load readings are built for Windows only: %w", errors.ErrUnsupported)

// ReadPower reports errors.ErrUnsupported on this platform; a caller
// treats the machine as on mains power.
func ReadPower() (Power, error) { return Power{BatteryPercent: -1}, errReadings }

// ReadCPUTimes reports errors.ErrUnsupported on this platform; a caller
// treats the cores as idle.
func ReadCPUTimes() (CPUTimes, error) { return CPUTimes{}, errReadings }
