package instrument

import (
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Each hardware adapter's memory, and one bound child's use, read from the
// graphics kernel's own figures.
//
// DXGI's adapter description states the adapter's fixed figures:
// DedicatedVideoMemory, DedicatedSystemMemory and SharedSystemMemory.
// IDXGIAdapter3::QueryVideoMemoryInfo states its segment groups for this
// process. An integrated adapter has one group, local, and that group is
// system memory: on the owner's Radeon 8060S (128 GiB installed, 123.6 GiB
// visible to Windows) DXGI states 3.83 GiB dedicated, 98.92 GiB shared, a
// local budget of 102 GiB and a non-local budget of zero. A discrete card
// states both groups: local is its video memory and non-local is system
// memory it reaches over the bus. Summing a discrete card's dedicated and
// shared figures read a 24 GiB card in a 64 GiB machine as 56 GiB.
var (
	dxgi               = windows.NewLazySystemDLL("dxgi.dll")
	createDXGIFactory1 = dxgi.NewProc("CreateDXGIFactory1")

	gdi32                 = windows.NewLazySystemDLL("gdi32.dll")
	kmtEnumAdapters2      = gdi32.NewProc("D3DKMTEnumAdapters2")
	kmtQueryVideoMemory   = gdi32.NewProc("D3DKMTQueryVideoMemoryInfo")
	kmtCloseAdapter       = gdi32.NewProc("D3DKMTCloseAdapter")
	iidIDXGIFactory1      = windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba, Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
	iidIDXGIAdapter3      = windows.GUID{Data1: 0x645967a4, Data2: 0x1392, Data3: 0x4310, Data4: [8]byte{0xa7, 0x98, 0x80, 0x53, 0xce, 0x3e, 0x93, 0xfd}}
	errAdapterUnavailable = errors.New("no hardware graphics adapter")
)

const (
	dxgiErrorNotFound   = 0x887A0002
	dxgiAdapterSoftware = 0x2
	// IUnknown, IDXGIFactory1, IDXGIAdapter1 and IDXGIAdapter3 vtable slots.
	vtblQueryInterface       = 0
	vtblRelease              = 2
	vtblEnumAdapters1        = 12
	vtblGetDesc1             = 10
	vtblQueryVideoMemoryInfo = 14
	// DXGI_MEMORY_SEGMENT_GROUP_LOCAL and _NON_LOCAL, which D3DKMT numbers
	// the same way.
	segmentLocal    = 0
	segmentNonLocal = 1
	stillActive     = 259
)

// dxgiAdapterDesc1 is DXGI_ADAPTER_DESC1.
type dxgiAdapterDesc1 struct {
	Description           [128]uint16
	VendorID              uint32
	DeviceID              uint32
	SubSysID              uint32
	Revision              uint32
	DedicatedVideoMemory  uintptr
	DedicatedSystemMemory uintptr
	SharedSystemMemory    uintptr
	AdapterLuid           windows.LUID
	Flags                 uint32
}

// dxgiVideoMemoryInfo is DXGI_QUERY_VIDEO_MEMORY_INFO.
type dxgiVideoMemoryInfo struct {
	Budget                  uint64
	CurrentUsage            uint64
	AvailableForReservation uint64
	CurrentReservation      uint64
}

// adapterVisible is one hardware adapter's GPU-visible bytes: its dedicated
// video memory, the system memory dedicated to it and the system memory it
// may share. Software adapters (the basic render driver) are left out.
func adapterVisible(desc dxgiAdapterDesc1) int64 {
	if desc.Flags&dxgiAdapterSoftware != 0 {
		return 0
	}
	total := uint64(desc.DedicatedVideoMemory) + uint64(desc.DedicatedSystemMemory) + uint64(desc.SharedSystemMemory)
	if total > 1<<62 {
		return 0
	}
	return int64(total)
}

// adapterRecord is one hardware adapter's memory and its LUID, which names
// the adapter's PDH rows and kernel handles for this boot only.
type adapterRecord struct {
	Adapter
	luid windows.LUID
}

// instance is the adapter's PDH instance token, "" for no adapter.
func (r adapterRecord) instance() string {
	if r.Visible() <= 0 {
		return ""
	}
	return adapterInstance(r.luid.HighPart, r.luid.LowPart)
}

// describeAdapter turns DXGI's description and segment groups into the
// adapter's record. groups is nil when QueryVideoMemoryInfo did not answer;
// the adapter then reads as sharing system memory, the figure before segment
// groups were read. An adapter is discrete when it has dedicated memory and
// the operating system gives it a non-local segment group: its local group
// is then its own memory. A software adapter has no record.
func describeAdapter(desc dxgiAdapterDesc1, groups *[2]dxgiVideoMemoryInfo) (adapterRecord, bool) {
	if adapterVisible(desc) <= 0 {
		return adapterRecord{}, false
	}
	record := adapterRecord{luid: desc.AdapterLuid, Adapter: Adapter{
		Name:      windows.UTF16ToString(desc.Description[:]),
		Dedicated: int64(uint64(desc.DedicatedVideoMemory) + uint64(desc.DedicatedSystemMemory)),
		Shared:    int64(uint64(desc.SharedSystemMemory)),
	}}
	if groups != nil {
		record.SegmentsOK = true
		record.Local = segmentGroup(groups[segmentLocal])
		record.NonLocal = segmentGroup(groups[segmentNonLocal])
		record.Discrete = record.Dedicated > 0 && record.NonLocal.Budget > 0
	}
	return record, true
}

func segmentGroup(info dxgiVideoMemoryInfo) SegmentGroup {
	clamp := func(v uint64) int64 { return int64(min(v, 1<<62)) }
	return SegmentGroup{Budget: clamp(info.Budget), Usage: clamp(info.CurrentUsage)}
}

// comObject is a COM interface pointer's target: its first word is the
// vtable. Only the slots named above are ever read.
type comObject struct{ vtbl *[32]uintptr }

// call calls slot of the object's vtable with the object as the first
// argument and returns the HRESULT. An address in args must come from
// outParam: call may grow the goroutine's stack after the address became a
// uintptr, and a stack variable would move from under the COM method.
func (o *comObject) call(slot int, args ...uintptr) uint32 {
	r, _, _ := syscall.SyscallN(o.vtbl[slot], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	return uint32(r)
}

// outParam allocates a COM method's out parameter on the heap, which never
// moves, and keeps it pinned until pin is unpinned.
func outParam[T any](pin *runtime.Pinner) *T {
	p := new(T)
	pin.Pin(p)
	return p
}

// AdapterCapacity is card:0's capacity: a discrete adapter's dedicated
// memory, or everything an integrated adapter can map. It is read from DXGI's
// adapter description, the operating system's fixed figure for the adapter;
// the segment groups' budgets only decide which kind the adapter is. Zero
// with an error when no hardware adapter answers.
func AdapterCapacity() (int64, error) {
	record, err := card0Adapter()
	return record.Capacity(), err
}

// card0Adapter is card:0: the hardware graphics adapter that can map the
// most memory. The first adapter DXGI enumerates wins a tie.
func card0Adapter() (adapterRecord, error) {
	records, err := readAdapters()
	if err != nil {
		return adapterRecord{}, err
	}
	return largestAdapter(records)
}

// readAdapters reads every hardware graphics adapter DXGI enumerates, in its
// order. An adapter whose segment groups do not answer keeps its description
// and reads as sharing system memory, with a log line.
func readAdapters() ([]adapterRecord, error) {
	if err := createDXGIFactory1.Find(); err != nil {
		return nil, err
	}
	var pin runtime.Pinner
	defer pin.Unpin()
	out := outParam[*comObject](&pin)
	hr, _, _ := createDXGIFactory1.Call(uintptr(unsafe.Pointer(&iidIDXGIFactory1)), uintptr(unsafe.Pointer(out))) //unchecked: COM returns the checked HRESULT in hr, not GetLastError
	factory := *out
	if uint32(hr) != 0 || factory == nil {
		return nil, fmt.Errorf("CreateDXGIFactory1: 0x%08x", uint32(hr))
	}
	defer factory.call(vtblRelease)
	var records []adapterRecord
	for index := uintptr(0); index < 64; index++ {
		slot := outParam[*comObject](&pin)
		hr := factory.call(vtblEnumAdapters1, index, uintptr(unsafe.Pointer(slot)))
		adapter := *slot
		if hr == dxgiErrorNotFound {
			break
		}
		if hr != 0 || adapter == nil {
			return nil, fmt.Errorf("EnumAdapters1(%d): 0x%08x", index, hr)
		}
		desc := outParam[dxgiAdapterDesc1](&pin)
		hr = adapter.call(vtblGetDesc1, uintptr(unsafe.Pointer(desc)))
		if hr != 0 {
			adapter.call(vtblRelease)
			return nil, fmt.Errorf("GetDesc1(%d): 0x%08x", index, hr)
		}
		groups, err := segmentGroups(adapter, &pin)
		adapter.call(vtblRelease)
		record, ok := describeAdapter(*desc, groups)
		if !ok {
			continue
		}
		if err != nil {
			slog.Warn("graphics adapter segment groups unread; the adapter reads as sharing system memory",
				"adapter", record.Name, "error", err)
		}
		records = append(records, record)
	}
	return records, nil
}

// segmentGroups reads the adapter's local and non-local segment groups for
// node 0 through IDXGIAdapter3::QueryVideoMemoryInfo.
func segmentGroups(adapter *comObject, pin *runtime.Pinner) (*[2]dxgiVideoMemoryInfo, error) {
	slot := outParam[*comObject](pin)
	if hr := adapter.call(vtblQueryInterface, uintptr(unsafe.Pointer(&iidIDXGIAdapter3)), uintptr(unsafe.Pointer(slot))); hr != 0 || *slot == nil {
		return nil, fmt.Errorf("QueryInterface(IDXGIAdapter3): 0x%08x", hr)
	}
	adapter3 := *slot
	defer adapter3.call(vtblRelease)
	groups := outParam[[2]dxgiVideoMemoryInfo](pin)
	for group := range uintptr(2) {
		if hr := adapter3.call(vtblQueryVideoMemoryInfo, 0, group, uintptr(unsafe.Pointer(&groups[group]))); hr != 0 {
			return nil, fmt.Errorf("QueryVideoMemoryInfo(group %d): 0x%08x", group, hr)
		}
	}
	return groups, nil
}

// largestAdapter picks card:0 from the hardware adapters' records.
func largestAdapter(records []adapterRecord) (adapterRecord, error) {
	var best adapterRecord
	for _, record := range records {
		if record.Visible() > best.Visible() {
			best = record
		}
	}
	if best.Visible() <= 0 {
		return adapterRecord{}, errAdapterUnavailable
	}
	return best, nil
}

// kmtAdapterInfo is D3DKMT_ADAPTERINFO.
type kmtAdapterInfo struct {
	Adapter uint32
	Luid    windows.LUID
	Sources uint32
	Precise int32
}

// kmtEnumAdapters is D3DKMT_ENUMADAPTERS2.
type kmtEnumAdapters struct {
	Count    uint32
	Adapters *kmtAdapterInfo
}

// kmtVideoMemoryInfo is D3DKMT_QUERYVIDEOMEMORYINFO.
type kmtVideoMemoryInfo struct {
	Process     windows.Handle
	Adapter     uint32
	Group       uint32
	Budget      uint64
	Usage       uint64
	Reservation uint64
	Available   uint64
	Physical    uint32
}

// ChildUsage measures one process's graphics memory through a handle on that
// exact process: the graphics kernel's current usage of the memory card:0's
// capacity counts. On a discrete card:0 that is the local segment group of
// that adapter, its own memory; otherwise it is both segment groups on every
// adapter the kernel enumerates. The handle is held across the whole read, so
// its PID cannot be reused meanwhile; the process's creation time must equal
// startID before the read and the process must still run after it. Any
// failure, an adapter with linked physical adapters included, withholds the
// whole figure.
func ChildUsage(pid int, startID string) (int64, error) {
	return childUsage(pid, startID, card0(false))
}

func childUsage(pid int, startID string, card adapterRecord) (int64, error) {
	if pid <= 0 || startID == "" {
		return 0, errors.New("child usage needs a process identity")
	}
	for _, proc := range []*windows.LazyProc{kmtEnumAdapters2, kmtQueryVideoMemory, kmtCloseAdapter} {
		if err := proc.Find(); err != nil {
			return 0, err
		}
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION, false, uint32(pid))
	if err != nil {
		if h, err = windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid)); err != nil {
			return 0, err
		}
	}
	defer windows.CloseHandle(h)
	same := func() error {
		var creation, exit, kernel, user windows.Filetime
		if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
			return err
		}
		if strconv.FormatInt(creation.Nanoseconds(), 10) != startID {
			return errors.New("process creation identity changed")
		}
		var code uint32
		if err := windows.GetExitCodeProcess(h, &code); err != nil {
			return err
		}
		if code != stillActive {
			return errors.New("process exited")
		}
		return nil
	}
	if err := same(); err != nil {
		return 0, err
	}
	var enum kmtEnumAdapters
	if status, _, _ := kmtEnumAdapters2.Call(uintptr(unsafe.Pointer(&enum))); status != 0 {
		return 0, fmt.Errorf("D3DKMTEnumAdapters2: 0x%08x", uint32(status))
	}
	if enum.Count == 0 || enum.Count > 64 {
		return 0, errAdapterUnavailable
	}
	adapters := make([]kmtAdapterInfo, enum.Count)
	enum.Adapters = &adapters[0]
	if status, _, _ := kmtEnumAdapters2.Call(uintptr(unsafe.Pointer(&enum))); status != 0 {
		return 0, fmt.Errorf("D3DKMTEnumAdapters2: 0x%08x", uint32(status))
	}
	adapters = adapters[:enum.Count]
	defer func() {
		for _, a := range adapters {
			closing := struct{ Adapter uint32 }{a.Adapter}
			//unchecked: a close failure leaves nothing this read can repair; the figure was already taken
			kmtCloseAdapter.Call(uintptr(unsafe.Pointer(&closing)))
		}
	}()
	query := func(adapter, group, physical uint32) (uint64, bool) {
		info := kmtVideoMemoryInfo{Process: h, Adapter: adapter, Group: group, Physical: physical}
		status, _, _ := kmtQueryVideoMemory.Call(uintptr(unsafe.Pointer(&info)))
		return info.Usage, status == 0
	}
	groups := uint32(2)
	if card.Discrete {
		groups = segmentLocal + 1
	}
	var total uint64
	for _, a := range adapters {
		if card.Discrete && a.Luid != card.luid {
			continue
		}
		if _, linked := query(a.Adapter, 0, 1); linked {
			return 0, errors.New("linked physical adapters are not measured")
		}
		for group := uint32(0); group < groups; group++ {
			usage, ok := query(a.Adapter, group, 0)
			if !ok {
				return 0, fmt.Errorf("D3DKMTQueryVideoMemoryInfo failed for an adapter")
			}
			total += usage
		}
	}
	if err := same(); err != nil {
		return 0, err
	}
	if total > 1<<62 {
		return 0, errors.New("child usage out of range")
	}
	return int64(total), nil
}
