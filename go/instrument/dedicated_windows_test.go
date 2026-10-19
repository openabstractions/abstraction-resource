package instrument

import (
	"testing"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

const giB = int64(1) << 30

// recordedAdapter is what DXGI states for one adapter, with the PDH rows the
// machine shows while one engine holds a model on it.
type recordedAdapter struct {
	desc   dxgiAdapterDesc1
	groups *[2]dxgiVideoMemoryInfo
	rows   map[string][]counter
}

func description(name string) (out [128]uint16) {
	copy(out[:], utf16.Encode([]rune(name)))
	return out
}

// recordedAdapters are a discrete 24 GiB card in a 64 GiB machine, in the
// shape DXGI states one (32 GiB of shared system memory, half the machine,
// and a non-local segment group with its own budget), and the owner's Radeon
// 8060S as DXGI stated it on 2026-12-12 (one local segment group, the
// non-local budget zero). The engine at PID 2147483640 holds 18 GiB of the
// discrete card's memory and 3 GiB of shared memory beside it.
var recordedAdapters = map[string]recordedAdapter{
	"discrete-24": {
		desc: dxgiAdapterDesc1{Description: description("Recorded discrete 24 GiB"),
			DedicatedVideoMemory: 24 << 30, SharedSystemMemory: 32 << 30,
			AdapterLuid: windows.LUID{LowPart: 0x0000D15C}},
		groups: &[2]dxgiVideoMemoryInfo{
			{Budget: 23_018_340_352, AvailableForReservation: 11_509_170_176},
			{Budget: 32_212_254_720, AvailableForReservation: 16_106_127_360},
		},
		rows: map[string][]counter{
			counterDedicatedUsage: {{instance: "pid_2147483640_luid_0x00000000_0x0000D15C_phys_0", value: 18 * giB}},
			counterTotalCommitted: {{instance: "pid_2147483640_luid_0x00000000_0x0000D15C_phys_0", value: 21 * giB}},
		},
	},
	"radeon-8060s": {
		desc: dxgiAdapterDesc1{Description: description("AMD Radeon(TM) 8060S Graphics"),
			DedicatedVideoMemory: 4_108_677_120, SharedSystemMemory: 106_213_045_043,
			AdapterLuid: windows.LUID{LowPart: 0x0000CB0F}},
		groups: &[2]dxgiVideoMemoryInfo{
			{Budget: 109_516_415_795, AvailableForReservation: 54_892_425_625},
			{},
		},
		rows: map[string][]counter{
			counterTotalCommitted: {{instance: "pid_2147483640_luid_0x00000000_0x0000CB0F_phys_0", value: 21 * giB}},
		},
	},
}

// useRecordedCard makes card:0 the named recorded adapter and the PDH reader
// answer its rows until t ends.
func useRecordedCard(t *testing.T, name string) adapterRecord {
	t.Helper()
	recorded, ok := recordedAdapters[name]
	if !ok {
		t.Fatalf("no recorded adapter %q", name)
	}
	record, ok := describeAdapter(recorded.desc, recorded.groups)
	if !ok {
		t.Fatalf("recorded adapter %q has no record", name)
	}
	savedRead, savedCard := readCounters, card0
	t.Cleanup(func() { readCounters, card0 = savedRead, savedCard })
	readCounters = func(paths ...string) ([]counter, error) {
		var out []counter
		for _, p := range paths {
			out = append(out, recorded.rows[p]...)
		}
		return out, nil
	}
	card0 = func(bool) adapterRecord { return record }
	return record
}

// A discrete card's dedicated memory is its own pool and its capacity; the
// shared system memory it may also map is reported beside it, carved from
// the machine's memory. Usage is the card's own memory (GPU-MEMORY-DEDICATED).
func TestRecordedDiscreteCardCountsDedicatedMemory(t *testing.T) {
	record := useRecordedCard(t, "discrete-24")
	if !record.Discrete || record.Dedicated != 24*giB || record.Shared != 32*giB {
		t.Fatalf("discrete card read %+v", record.Adapter)
	}
	if record.Local.Budget != 23_018_340_352 || record.NonLocal.Budget != 32_212_254_720 || record.Name != "Recorded discrete 24 GiB" {
		t.Fatalf("segment groups or name not reported: %+v", record.Adapter)
	}
	reading, err := GPUCounters().Read(Card0)
	if err != nil {
		t.Fatal(err)
	}
	if reading.Capacity != 24*giB {
		t.Fatalf("card:0 capacity %.1f GiB, want the card's 24 GiB of dedicated memory", float64(reading.Capacity)/float64(giB))
	}
	if len(reading.Samples) != 1 || reading.Samples[0].Amount != 18*giB {
		t.Fatalf("card:0 holders %+v, want the engine's 18 GiB of dedicated memory", reading.Samples)
	}
	if pool := PoolOf(GPUCounters(), Card0); pool != Card0 {
		t.Fatalf("discrete card:0 spends pool %q, want its own", pool)
	}
}

// An integrated adapter's main pool is system memory: its capacity is
// everything it maps, carved from memory, and its usage every byte a process
// committed on it. The owner's Radeon 8060S reads as it did before the fix.
func TestRecordedIntegratedAdapterSharesSystemMemory(t *testing.T) {
	record := useRecordedCard(t, "radeon-8060s")
	if record.Discrete || record.Dedicated != 4_108_677_120 || record.Shared != 106_213_045_043 {
		t.Fatalf("integrated adapter read %+v", record.Adapter)
	}
	reading, err := GPUCounters().Read(Card0)
	if err != nil {
		t.Fatal(err)
	}
	if reading.Capacity != 4_108_677_120+106_213_045_043 {
		t.Fatalf("card:0 capacity %d, want dedicated and shared together", reading.Capacity)
	}
	if len(reading.Samples) != 1 || reading.Samples[0].Amount != 21*giB {
		t.Fatalf("card:0 holders %+v, want the engine's 21 GiB committed", reading.Samples)
	}
	if pool := PoolOf(GPUCounters(), Card0); pool != Memory {
		t.Fatalf("integrated card:0 spends pool %q, want memory", pool)
	}
}

// An adapter whose segment groups did not answer reads as sharing system
// memory, the figure before they were read. A machine with an integrated
// adapter and a discrete card takes the discrete card as card:0: it maps the
// most memory.
func TestAdapterKindFallbacksAndChoice(t *testing.T) {
	discrete := recordedAdapters["discrete-24"]
	unread, _ := describeAdapter(discrete.desc, nil)
	if unread.Discrete || unread.SegmentsOK || unread.Capacity() != 56*giB || unread.Pool() != Memory {
		t.Fatalf("unread segment groups read %+v", unread.Adapter)
	}
	igpu, _ := describeAdapter(dxgiAdapterDesc1{DedicatedVideoMemory: 512 << 20, SharedSystemMemory: 32 << 30,
		AdapterLuid: windows.LUID{LowPart: 0x1}}, &[2]dxgiVideoMemoryInfo{{Budget: 30 << 30}, {}})
	card, _ := describeAdapter(discrete.desc, discrete.groups)
	best, err := largestAdapter([]adapterRecord{igpu, card})
	if err != nil || best.luid != card.luid || best.Capacity() != 24*giB {
		t.Fatalf("card:0 = %+v, %v; want the discrete card", best, err)
	}
}
