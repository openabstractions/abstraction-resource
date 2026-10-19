// Package service is abstraction.resource/table@1 over an instrument and the
// claims the machine's host adapters make.
package service

import (
	"sort"
	"strings"
	"sync"
	"time"

	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

// DefaultAge is how long a sample stands for a reader that did not ask for a
// fresh one. The unload measurement in
// research/resources/MEASUREMENT-2026-09-22.md saw the counters agree with LM
// Studio's reply within one 300 ms poll, so a two-second table is never more
// than a moment behind what a person is watching, and a window that repaints
// on a clock does not re-read the whole counter set every frame.
const DefaultAge = 2 * time.Second

// A Claim is a row no instrument measured. A host adapter's own model list is
// the engine's claim that the model is resident; it carries no amount, because
// the hosts measured in
// research/resources/MEASUREMENT-2026-09-22.md report none (CONTRACT.md
// RES-T3).
//
// Program names the claimant as rights names a subject where there is one: an
// absolute image path or a package family. An attached HTTP engine has no
// proven image, and its rows name it host:<name> with an empty account.
// Lease and Amount are set only by the lease book, which supplies its live
// leases as claims so that one reader of the table sees grants and holds
// together (CONTRACT.md RES-T3, RES-A1). A lease's amount is the grant the
// service itself wrote down, not an adapter's estimate of what is resident;
// held still sums the verified rows alone, so a granted lease is never added
// to the bytes an instrument measured.
type Claim struct {
	Resource string
	Program  string
	Account  string
	Grant    string
	Detail   string
	Since    time.Time
	Lease    string
	Amount   int64
}

// Claims supplies the claimed rows of this machine at the moment it is called.
// It must not call back into the table.
type Claims func() []Claim

// tableCredit finishes one attribution using the captured Book facts. Its
// result is current when those facts still match under the Book lock.
type tableCredit func(samples []instrument.Sample) (leases []string, current bool)

// JoinClaims reads each source in turn. Nil sources are skipped, so a
// composition can name a source it has not built yet.
func JoinClaims(sources ...Claims) Claims {
	return func() []Claim {
		var out []Claim
		for _, source := range sources {
			if source != nil {
				out = append(out, source()...)
			}
		}
		return out
	}
}

// A Table answers abstraction.resource/table@1 from one instrument and one
// source of claims. It holds no resource and changes nothing.
type Table struct {
	instrument instrument.Instrument
	claims     Claims
	age        time.Duration
	now        func() time.Time
	refresh    func()
	// prepareCredit captures the Book facts before a measurement and always
	// returns its attribution check.
	prepareCredit func(resource string) tableCredit

	mu     sync.Mutex
	cached map[string]instrument.Reading
}

// NewTable builds the table. A nil instrument is instrument.None, nil claims
// are no claims, and a non-positive age is DefaultAge.
func NewTable(in instrument.Instrument, claims Claims, age time.Duration) *Table {
	if in == nil {
		in = instrument.None()
	}
	if age <= 0 {
		age = DefaultAge
	}
	return &Table{instrument: in, claims: claims, age: age, now: time.Now, cached: map[string]instrument.Reading{}}
}

// SetRefresh installs what a fresh Holders calls before it rereads claims. A
// claims source whose evidence is a host's own last survey (hostClaims in
// serve/runtime_resources.go) does not itself provoke a new one, because a
// claims callback that surveyed would loop against a residency reader that
// asks the table; refresh is the table's own way of asking for a new survey
// without that loop (CONTRACT.md RES-T3). A table with no hook rereads its
// claims exactly as it already did: JoinClaims's sources are called on every
// Holders, refresh or not.
func (t *Table) SetRefresh(refresh func()) { t.refresh = refresh }

// Instrument names what measures for this table.
func (t *Table) Instrument() string { return t.instrument.Name() }

// poolOf is the resource whose pool resource spends, as the instrument
// declares it (CONTRACT.md RES-L2). Claims never declare a pool: an engine's
// report is not a capacity source.
func (t *Table) poolOf(resource string) string { return instrument.PoolOf(t.instrument, resource) }

// Pool is the bytes resource's pool holds, for deciding what is free. It is
// the capacity Holders reports, so the lease book, the model catalogue's fit
// rule, the runtime's context plan and every client reading the table over
// the wire take one figure (CONTRACT.md RES-L2). It reads the instrument's
// last sample and asks no holder. An acquire still decides at load time: on a
// machine whose card cannot be read, Fit may say a model fits and the later
// acquire answers unavailable.
func (t *Table) Pool(resource string) int64 {
	state, _, err := t.snapshot(resource, false)
	if err != nil {
		return t.pool(resource, 0, false)
	}
	return state.Capacity
}

// pool is the one capacity rule, applied to a capacity the instrument
// measured. Capacity comes from the service's own instrument and from the
// machine's memory figure, never from a claim, an engine's report or a
// host's survey. The instrument's capacity for the resource stands where it
// has one: the GPU-visible memory DXGI states for the adapter on Windows,
// Metal's recommended working set on a Mac. A resource the instrument
// declares carved from another (a card carved from memory) takes that
// resource's capacity where the instrument measured one. Otherwise memory is
// the machine's physical memory, and a card carved from it is that memory
// less the system's reserve (instrument.SharedCardCapacity). A card the
// instrument cannot read at all (a basic display adapter, a virtual
// machine's) is read as carved from memory too. A resource that is its own
// pool and has no capacity has no pool, and every request there asks the
// holders.
func (t *Table) pool(resource string, capacity int64, readable bool) int64 {
	if capacity > 0 {
		return capacity
	}
	key := t.poolOf(resource)
	if key == resource && !readable && strings.HasPrefix(resource, instrument.CardPrefix) {
		key = instrument.Memory
	}
	if key != resource {
		if reading, err := t.read(key, false); err == nil && reading.Capacity > 0 {
			return reading.Capacity
		}
	}
	if key != instrument.Memory {
		return 0
	}
	memory := instrument.MachineMemory()
	if strings.HasPrefix(resource, instrument.CardPrefix) {
		return instrument.SharedCardCapacity(memory)
	}
	return memory
}

// importAttribution is implemented by an instrument that records whether a
// process's figure includes device memory the process imported from another
// process's export. The answer is a measured fact of the instrument; one
// without a recorded measurement does not implement it (RES-L13).
type importAttribution interface {
	AttributesImports() bool
}

// attributesImports is the instrument's recorded import attribution, false
// where it records none.
func (t *Table) attributesImports() bool {
	fact, ok := t.instrument.(importAttribution)
	return ok && fact.AttributesImports()
}

func (t *Table) verifiedProcessSamples() bool {
	proof, ok := t.instrument.(instrument.ProcessSampleIdentity)
	return ok && proof.VerifiedProcessSamples()
}

// Resources are the resources this machine's instrument and adapters can
// report, in order and without repetition.
func (t *Table) Resources() (wire.ResourceList, error) {
	seen := map[string]bool{}
	out := wire.ResourceList{Resources: []string{}, Observed: stamp(t.now())}
	for _, r := range t.instrument.Resources() {
		if r != "" && !seen[r] {
			seen[r], out.Resources = true, append(out.Resources, r)
		}
	}
	for _, c := range t.claimed() {
		if c.Resource != "" && !seen[c.Resource] {
			seen[c.Resource], out.Resources = true, append(out.Resources, c.Resource)
		}
	}
	return out, nil
}

// Holders is who holds resource now. fresh reads the instrument again and, if
// the table was given a refresh hook, asks it for a new survey first, so a
// claimed host: row a survey would no longer report is gone from a fresh read
// too and not just from the verified rows (CONTRACT.md RES-T3). A caller that
// did not ask for fresh reads the instrument's last sample while it is inside
// the age bound; claims are read on every call regardless, which costs a map
// read of whatever the runtime last surveyed.
func (t *Table) Holders(resource string, fresh bool) (wire.ResourceState, error) {
	state, _, err := t.snapshot(resource, fresh)
	return state, err
}

// snapshot gives the lease book the same instrument samples as the public
// rows it reports. Process identities stay inside the service boundary.
func (t *Table) snapshot(resource string, fresh bool) (wire.ResourceState, []instrument.Sample, error) {
	observation, credited, err := t.readWithCredit(resource, fresh)
	if err != nil {
		return wire.ResourceState{}, nil, err
	}
	state := t.project(resource, observation, credited)
	return state, observation.reading.Samples, nil
}

type tableObservation struct {
	reading  instrument.Reading
	capacity int64
}

func (t *Table) measure(resource string, fresh bool) (tableObservation, error) {
	reading, err := t.read(resource, fresh)
	if err != nil {
		return tableObservation{}, err
	}
	return tableObservation{reading: reading, capacity: t.pool(resource, reading.Capacity, true)}, nil
}

func (t *Table) readWithCredit(resource string, fresh bool) (tableObservation, []string, error) {
	prepare := t.prepareCredit
	var finish tableCredit
	if prepare != nil {
		finish = prepare(resource)
	}
	if fresh && t.refresh != nil {
		t.refresh()
	}
	observation, err := t.measure(resource, fresh)
	if err != nil {
		return tableObservation{}, nil, err
	}
	if prepare == nil {
		return observation, nil, nil
	}
	credited, current := finish(observation.reading.Samples)
	if current {
		return observation, credited, nil
	}

	// A displaced read gets one fresh reading. An in-age sample from the
	// first attempt cannot establish that the new Book facts were present.
	finish = prepare(resource)
	observation, err = t.measure(resource, true)
	if err != nil {
		return tableObservation{}, nil, err
	}
	credited, current = finish(observation.reading.Samples)
	if !current {
		credited = nil
	}
	return observation, credited, nil
}

func (t *Table) project(resource string, observation tableObservation, credited []string) wire.ResourceState {
	state := wire.ResourceState{Resource: resource, Capacity: observation.capacity, Holders: []wire.Holder{},
		Observed: stamp(observation.reading.At), Instrument: t.instrument.Name()}
	for i, s := range observation.reading.Samples {
		program := s.Program
		if program == "" {
			program = s.Image
		}
		row := wire.Holder{Program: program, Account: s.Account,
			Amount: s.Amount, Evidence: wire.EvidenceVerified, Detail: s.Detail}
		if i < len(credited) {
			row.Lease = credited[i]
		}
		state.Holders = append(state.Holders, row)
		state.Held += s.Amount
	}
	for _, c := range t.claimed() {
		if c.Resource != resource {
			continue
		}
		row := wire.Holder{Program: c.Program, Account: c.Account, Evidence: wire.EvidenceClaimed,
			Grant: c.Grant, Detail: c.Detail, Lease: c.Lease, Amount: c.Amount}
		if !c.Since.IsZero() {
			row.Since = stamp(c.Since)
		}
		state.Holders = append(state.Holders, row)
	}
	return state
}

// read returns the reading Holders reports: the cached one while it is inside
// the age bound and fresh was not asked for, and a new one otherwise.
func (t *Table) read(resource string, fresh bool) (instrument.Reading, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !fresh {
		if cached, ok := t.cached[resource]; ok && t.now().Sub(cached.At) < t.age {
			return cached, nil
		}
	}
	reading, err := t.instrument.Read(resource)
	if err != nil {
		return instrument.Reading{}, err
	}
	if reading.At.IsZero() {
		reading.At = t.now()
	}
	reading.Resource = resource
	t.cached[resource] = reading
	return reading, nil
}

// claimed is the claims of this machine, sorted so two readings of an
// unchanged machine are the same table.
func (t *Table) claimed() []Claim {
	if t.claims == nil {
		return nil
	}
	out := t.claims()
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Program != out[j].Program {
			return out[i].Program < out[j].Program
		}
		return out[i].Detail < out[j].Detail
	})
	return out
}

// stamp writes the contract's timestamp: rfc3339 with microseconds, in UTC.
func stamp(at time.Time) string { return wire.FormatTimestamp(at) }
