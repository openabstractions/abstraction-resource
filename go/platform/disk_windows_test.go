package platform

import (
	"os"
	"testing"
	"time"
)

// RES-P1: the volume's disk counters come from the platform's own call with
// no elevation and move forward; the busy share lies between 0 and 1.
func TestReadDiskTimes(t *testing.T) {
	dir := t.TempDir()
	a, err := ReadDiskTimes(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+`\probe`, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	b, err := ReadDiskTimes(dir)
	if err != nil {
		t.Fatal(err)
	}
	if a.At <= 0 || b.At <= a.At || b.Idle < a.Idle {
		t.Fatalf("readings %+v then %+v", a, b)
	}
	if share, ok := b.Busy(a); !ok || share < 0 || share > 1 {
		t.Fatalf("busy %v (%v)", share, ok)
	}
	if _, err := ReadDiskTimes("relative"); err == nil {
		t.Fatal("a relative path was read")
	}
}

// RES-P1: the busy share is one less the idle share of the time that passed.
func TestDiskBusy(t *testing.T) {
	const s = int64(time.Second / 100)
	a := DiskTimes{Idle: 10 * s, At: 20 * s}
	for _, c := range []struct {
		b    DiskTimes
		want float64
		ok   bool
	}{
		{DiskTimes{Idle: 11 * s, At: 22 * s}, 0.5, true},
		{DiskTimes{Idle: 12 * s, At: 22 * s}, 0, true},
		{DiskTimes{Idle: 13 * s, At: 22 * s}, 0, true},
		{a, 0, false},
		{DiskTimes{Idle: 9 * s, At: 22 * s}, 0, false},
	} {
		if got, ok := c.b.Busy(a); got != c.want || ok != c.ok {
			t.Errorf("%+v: %v (%v), want %v (%v)", c.b, got, ok, c.want, c.ok)
		}
	}
}
