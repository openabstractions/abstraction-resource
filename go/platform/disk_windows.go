package platform

import (
	"fmt"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ioctlDiskPerformance is IOCTL_DISK_PERFORMANCE: CTL_CODE(IOCTL_DISK_BASE,
// 0x0008, METHOD_BUFFERED, FILE_ANY_ACCESS).
const ioctlDiskPerformance = 0x70020

// diskPerformance is DISK_PERFORMANCE.
type diskPerformance struct {
	bytesRead, bytesWritten int64
	readTime, writeTime     int64
	idleTime                int64
	readCount, writeCount   uint32
	queueDepth, splitCount  uint32
	queryTime               int64
	storageDeviceNumber     uint32
	storageManagerName      [8]uint16
}

// ReadDiskTimes reads the disk counters of the volume that holds path, an
// absolute path, with IOCTL_DISK_PERFORMANCE on a handle opened with no
// access rights, which needs no elevation. Idle is the counters' idle time
// and At their query time.
func ReadDiskTimes(path string) (DiskTimes, error) {
	if !filepath.IsAbs(path) {
		return DiskTimes{}, fmt.Errorf("platform: disk times of %q: not an absolute path", path)
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return DiskTimes{}, err
	}
	var mount [windows.MAX_PATH + 1]uint16
	if err := windows.GetVolumePathName(p, &mount[0], uint32(len(mount))); err != nil {
		return DiskTimes{}, fmt.Errorf("platform: the volume of %s: %w", path, err)
	}
	var guid [64]uint16
	if err := windows.GetVolumeNameForVolumeMountPoint(&mount[0], &guid[0], uint32(len(guid))); err != nil {
		return DiskTimes{}, fmt.Errorf("platform: the volume name of %s: %w", windows.UTF16ToString(mount[:]), err)
	}
	// The volume itself is opened by its name without the trailing slash.
	name, err := windows.UTF16PtrFromString(strings.TrimSuffix(windows.UTF16ToString(guid[:]), `\`))
	if err != nil {
		return DiskTimes{}, err
	}
	h, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return DiskTimes{}, fmt.Errorf("platform: opening the volume of %s: %w", path, err)
	}
	//unchecked: a handle with no access rights, used for one query
	defer windows.CloseHandle(h)
	var perf diskPerformance
	var n uint32
	if err := windows.DeviceIoControl(h, ioctlDiskPerformance, nil, 0, (*byte)(unsafe.Pointer(&perf)), uint32(unsafe.Sizeof(perf)), &n, nil); err != nil {
		return DiskTimes{}, fmt.Errorf("platform: the disk counters of %s: %w", path, err)
	}
	return DiskTimes{Idle: perf.idleTime, At: perf.queryTime}, nil
}
