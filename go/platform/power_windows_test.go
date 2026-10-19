package platform

import (
	"errors"
	"testing"
	"time"
)

// RES-P1: SYSTEM_POWER_STATUS reads as the power source: AC offline is battery,
// an unknown line status is an error, and the charge is known only for a
// present battery.
func TestPowerFromSystemPowerStatus(t *testing.T) {
	for _, c := range []struct {
		name string
		s    systemPowerStatus
		want Power
		err  error
	}{
		{"battery", systemPowerStatus{acLineStatus: acOffline, batteryFlag: 0, batteryLifePercent: 57}, Power{OnBattery: true, BatteryPercent: 57}, nil},
		{"mains, charging", systemPowerStatus{acLineStatus: acOnline, batteryFlag: 8, batteryLifePercent: 90}, Power{BatteryPercent: 90}, nil},
		{"desktop", systemPowerStatus{acLineStatus: acOnline, batteryFlag: batteryNone, batteryLifePercent: 255}, Power{BatteryPercent: -1}, nil},
		{"unknown", systemPowerStatus{acLineStatus: 255, batteryFlag: batteryUnknown, batteryLifePercent: 255}, Power{BatteryPercent: -1}, errPowerUnknown},
	} {
		got, err := powerFrom(c.s)
		if got != c.want || !errors.Is(err, c.err) {
			t.Errorf("%s: %+v, %v; want %+v, %v", c.name, got, err, c.want, c.err)
		}
	}
}

// RES-P1: the readings come from the platform's own calls and move forward; the
// share others keep busy excludes this process's own work.
func TestReadCPUTimes(t *testing.T) {
	a, err := ReadCPUTimes()
	if err != nil {
		t.Fatal(err)
	}
	if a.Idle <= 0 || a.Busy <= 0 {
		t.Fatalf("reading %+v", a)
	}
	// Windows can state a little less idle time than a moment before, so the
	// test works until every reading has moved forward.
	b := a
	for b.Self <= a.Self || b.Idle <= a.Idle || b.Busy <= a.Busy {
		if t.Context().Err() != nil {
			t.Fatalf("readings %+v then %+v", a, b)
		}
		if b, err = ReadCPUTimes(); err != nil {
			t.Fatal(err)
		}
	}
	share, ok := b.OthersBusy(a)
	if !ok || share < 0 || share > 1 {
		t.Fatalf("others busy %v (%v)", share, ok)
	}
	if _, err := ReadPower(); err != nil && !errors.Is(err, errPowerUnknown) {
		t.Fatal(err)
	}
}

// RES-P1: the share others keep busy is their busy time over all core time.
func TestOthersBusy(t *testing.T) {
	s := time.Second
	a := CPUTimes{Idle: 10 * s, Busy: 10 * s, Self: s}
	for _, c := range []struct {
		b    CPUTimes
		want float64
		ok   bool
	}{
		{CPUTimes{Idle: 12 * s, Busy: 12 * s, Self: s}, 0.5, true},
		{CPUTimes{Idle: 12 * s, Busy: 12 * s, Self: 3 * s}, 0, true},
		{CPUTimes{Idle: 11 * s, Busy: 13 * s, Self: 2 * s}, 0.5, true},
		{a, 0, false},
		{CPUTimes{Idle: 9 * s, Busy: 12 * s}, 0, false},
	} {
		if got, ok := c.b.OthersBusy(a); got != c.want || ok != c.ok {
			t.Errorf("%+v: %v (%v), want %v (%v)", c.b, got, ok, c.want, c.ok)
		}
	}
}
