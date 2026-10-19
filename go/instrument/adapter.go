package instrument

// SegmentGroup is one memory segment group of a graphics adapter as the
// operating system states it for this process: its budget and current usage.
// Both are display figures. The budget moves under memory pressure and is
// this process's share, so capacity is never read from it.
type SegmentGroup struct {
	Budget int64
	Usage  int64
}

// Adapter is one hardware graphics adapter's memory. Each adapter is its own
// record, so the figures stay per adapter when every adapter is numbered
// card:<n> (GPU-PER-ADAPTER).
//
// Dedicated is the memory the adapter alone uses: its video memory and any
// system memory reserved for it at boot. Shared is the system memory the
// adapter may also map, carved from the machine's memory. A discrete adapter
// has dedicated memory as its own pool and reaches shared memory over the
// bus. An integrated adapter has system memory as its main pool: its local
// segment group is system memory, and the operating system gives it no
// non-local group. Local and NonLocal carry the segment groups when the
// platform read them.
type Adapter struct {
	// Name is the adapter's description, for display only; "" when unread.
	Name       string
	Dedicated  int64
	Shared     int64
	Discrete   bool
	SegmentsOK bool
	Local      SegmentGroup
	NonLocal   SegmentGroup
}

// Visible is every byte the adapter can map, dedicated and shared together.
// card:0 is the hardware adapter with the most: a discrete card in a machine
// that also has an integrated one maps its own memory and the shared window.
func (a Adapter) Visible() int64 { return a.Dedicated + a.Shared }

// Capacity is the bytes the scheduler admits against on this adapter. A
// discrete adapter's is its dedicated memory; spilling into shared memory
// over the bus is not capacity. An integrated adapter's is everything it can
// map, the pool it shares with the machine.
func (a Adapter) Capacity() int64 {
	if a.Discrete {
		return a.Dedicated
	}
	return a.Visible()
}

// Pool is the resource whose bytes the adapter's card spends: "" for a
// discrete adapter, which is its own pool, and memory for an integrated one
// or one not read, so card and memory leases count against each other there.
func (a Adapter) Pool() string {
	if a.Discrete {
		return ""
	}
	return Memory
}
