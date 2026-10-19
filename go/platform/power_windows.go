package platform

import (
	"errors"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	getSystemPowerStatus = kernel32.NewProc("GetSystemPowerStatus")
	getSystemTimes       = kernel32.NewProc("GetSystemTimes")
)

// systemPowerStatus is SYSTEM_POWER_STATUS.
type systemPowerStatus struct {
	acLineStatus        byte
	batteryFlag         byte
	batteryLifePercent  byte
	systemStatusFlag    byte
	batteryLifeTime     uint32
	batteryFullLifeTime uint32
}

// ACLineStatus values and the BatteryFlag bit for no system battery.
const (
	acOffline      = 0
	acOnline       = 1
	batteryNone    = 128
	batteryUnknown = 255
)

// errPowerUnknown: Windows reports an unknown AC line status.
var errPowerUnknown = errors.New("platform: Windows reports an unknown power source")

// ReadPower reads the power source with GetSystemPowerStatus. An unknown
// AC line status is an error.
func ReadPower() (Power, error) {
	var s systemPowerStatus
	if r, _, err := getSystemPowerStatus.Call(uintptr(unsafe.Pointer(&s))); r == 0 {
		return Power{BatteryPercent: -1}, err
	}
	return powerFrom(s)
}

// powerFrom reads a SYSTEM_POWER_STATUS.
func powerFrom(s systemPowerStatus) (Power, error) {
	p := Power{BatteryPercent: -1}
	if s.batteryFlag != batteryUnknown && s.batteryFlag&batteryNone == 0 && s.batteryLifePercent <= 100 {
		p.BatteryPercent = int(s.batteryLifePercent)
	}
	switch s.acLineStatus {
	case acOffline:
		p.OnBattery = true
	case acOnline:
	default:
		return p, errPowerUnknown
	}
	return p, nil
}

// filetimeDuration is a FILETIME count of 100 ns intervals as a duration.
func filetimeDuration(f windows.Filetime) time.Duration {
	return time.Duration(uint64(f.HighDateTime)<<32|uint64(f.LowDateTime)) * 100
}

// ReadCPUTimes reads the machine's core times with GetSystemTimes, whose
// kernel time includes the idle time, and this process's with
// GetProcessTimes.
func ReadCPUTimes() (CPUTimes, error) {
	var idle, kernel, user windows.Filetime
	if r, _, err := getSystemTimes.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user))); r == 0 {
		return CPUTimes{}, err
	}
	var created, exited, selfKernel, selfUser windows.Filetime
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &created, &exited, &selfKernel, &selfUser); err != nil {
		return CPUTimes{}, err
	}
	i := filetimeDuration(idle)
	return CPUTimes{
		Idle: i,
		Busy: filetimeDuration(kernel) - i + filetimeDuration(user),
		Self: filetimeDuration(selfKernel) + filetimeDuration(selfUser),
	}, nil
}
