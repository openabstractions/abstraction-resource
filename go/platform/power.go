package platform

import "time"

// Power is the machine's power source, as the platform reports it.
type Power struct {
	// OnBattery: the machine runs from its battery, with no mains power.
	OnBattery bool
	// BatteryPercent is the charge left, -1 when the platform does not
	// know it or the machine has no battery.
	BatteryPercent int
}

// CPUTimes are the processors' times since boot, summed over every core,
// and the busy time of this process's own threads.
type CPUTimes struct {
	// Idle and Busy are the machine's idle and busy core time.
	Idle, Busy time.Duration
	// Self is the core time this process spent, in kernel and user mode.
	Self time.Duration
}

// OthersBusy is the share of core time, from 0 to 1, that programs other
// than this one kept busy between earlier and t. ok is false when no core
// time passed between the two readings, or the readings are out of order.
func (t CPUTimes) OthersBusy(earlier CPUTimes) (share float64, ok bool) {
	idle, busy, self := t.Idle-earlier.Idle, t.Busy-earlier.Busy, t.Self-earlier.Self
	if idle < 0 || busy < 0 || idle+busy <= 0 {
		return 0, false
	}
	others := busy - max(self, 0)
	if others < 0 {
		others = 0
	}
	return float64(others) / float64(idle+busy), true
}

// DiskTimes are a volume's disk counters as the disk driver keeps them, in
// 100 ns ticks: the time its disks were idle since the counters started,
// and the time of the reading.
type DiskTimes struct {
	Idle, At int64
}

// Busy is the share of time, from 0 to 1, the volume's disks were busy
// between earlier and t. ok is false when no time passed between the two
// readings, or the readings are out of order.
func (t DiskTimes) Busy(earlier DiskTimes) (share float64, ok bool) {
	idle, elapsed := t.Idle-earlier.Idle, t.At-earlier.At
	if idle < 0 || elapsed <= 0 {
		return 0, false
	}
	return 1 - min(float64(idle)/float64(elapsed), 1), true
}
