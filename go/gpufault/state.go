package gpufault

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"time"

	"github.com/openabstractions/abstraction-cas/go"
)

// stateFile is the quarantine as it is kept across restarts. A driver reset
// can end the provider with its engines, and a quarantine that a restart
// forgets is a crash loop with extra steps (RES-G3).
type stateFile struct {
	Version int               `json:"version"`
	Entries []QuarantineEntry `json:"entries"`
}

const stateVersion = 1
const stateLimit = 1 << 20

// ErrDamagedQuarantine is a quarantine file that exists and cannot be used:
// not JSON, another version, or an entry whose key is not its fingerprint's.
var ErrDamagedQuarantine = errors.New("the quarantine file is damaged")

func loadState(path string) ([]QuarantineEntry, error) {
	data, err := readState(path)
	if err != nil {
		return nil, err
	}
	return decodeState(path, data)
}

func readState(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	data, err := cas.ReadLimitContext(context.Background(), path, stateLimit)
	if errors.Is(err, cas.ErrTooLarge) {
		return nil, fmt.Errorf("gpufault: %w: %s: %w", ErrDamagedQuarantine, path, err)
	}
	return data, err
}

func decodeState(path string, data []byte) ([]QuarantineEntry, error) {
	if data == nil {
		return nil, nil
	}
	var state stateFile
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("gpufault: %w: %s is not JSON: %v", ErrDamagedQuarantine, path, err)
	}
	if state.Version != stateVersion {
		return nil, fmt.Errorf("gpufault: %w: %s has version %d, not %d", ErrDamagedQuarantine, path, state.Version, stateVersion)
	}
	for _, e := range state.Entries {
		if e.Key == "" || e.Key != e.Fingerprint.Key() {
			return nil, fmt.Errorf("gpufault: %w: %s has an entry whose key does not match its fingerprint", ErrDamagedQuarantine, path)
		}
	}
	return state.Entries, nil
}

// archiveDamagedState uses the native CAS mutation. Tests supply a returned
// sync error after a real archive completes.
var archiveDamagedState = cas.SetAside

// openState is loadState that moves a damaged file aside and starts empty:
// a quarantine a provider cannot read must neither stop the provider nor be
// lost (RES-G3). moved is where a damaged file went; why is its damage.
func openState(path string, now time.Time) (entries []QuarantineEntry, data []byte, moved string, why error, err error) {
	for {
		data, err = readState(path)
		if err == nil {
			entries, err = decodeState(path, data)
		}
		if !errors.Is(err, ErrDamagedQuarantine) {
			return entries, data, "", nil, err
		}
		moved, moveErr := archiveDamagedState(path, stateLimit, func(current []byte) bool {
			_, err := decodeState(path, current)
			return errors.Is(err, ErrDamagedQuarantine)
		}, now)
		if errors.Is(moveErr, cas.ErrChanged) {
			continue
		}
		if moved != "" {
			return nil, nil, moved, ErrDamagedQuarantine, moveErr
		}
		return nil, nil, "", err, fmt.Errorf("gpufault: moving the damaged quarantine %s aside: %w", path, moveErr)
	}
}

// saveLocked replaces the quarantine through the durable CAS writer; g.mu is held.
func (g *Guard) saveLocked() error {
	path := g.opts.State
	if path == "" {
		return nil
	}
	if g.stateDamaged {
		return ErrDamagedQuarantine
	}
	state := stateFile{Version: stateVersion, Entries: make([]QuarantineEntry, 0, len(g.quarantine))}
	for _, e := range g.quarantine {
		state.Entries = append(state.Entries, *e)
	}
	sort.Slice(state.Entries, func(i, j int) bool { return state.Entries[i].Key < state.Entries[j].Key })
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := cas.ReplaceLimit(path, stateLimit, data); err != nil {
		return err
	}
	g.stateData = data
	return nil
}

// refreshLocked rereads the state file when another process changed it, so
// a person's clear reaches the running provider at its next check; g.mu is
// held. A file that cannot be read keeps the quarantine in memory.
func (g *Guard) refreshLocked() {
	if g.opts.State == "" {
		return
	}
	data, err := readState(g.opts.State)
	if err != nil {
		if !g.stateDamaged {
			g.report(err)
		}
		if errors.Is(err, ErrDamagedQuarantine) {
			g.stateDamaged = true
		}
		return
	}
	if !g.stateDamaged && (data == nil) == (g.stateData == nil) && bytes.Equal(data, g.stateData) {
		return
	}
	entries, err := decodeState(g.opts.State, data)
	if err != nil {
		if !g.stateDamaged || !bytes.Equal(data, g.stateData) {
			g.report(err)
		}
		g.stateData = data
		g.stateDamaged = true
		return
	}
	g.stateData = data
	g.stateDamaged = false
	g.quarantine = map[string]*QuarantineEntry{}
	for i := range entries {
		e := entries[i]
		g.quarantine[e.Key] = &e
	}
}

// ReadQuarantine is the quarantine kept at path. A damaged file reads an
// error wrapping ErrDamagedQuarantine and stays where it is.
func ReadQuarantine(path string) ([]QuarantineEntry, error) { return loadState(path) }

// DamagedQuarantines are the damaged quarantine files moved aside beside
// path, oldest first.
func DamagedQuarantines(path string) []string {
	if path == "" {
		return nil
	}
	//unchecked: a pattern made of a file name and a literal suffix is always valid
	found, _ := filepath.Glob(path + ".bad-*")
	sort.Strings(found)
	return found
}

// ClearQuarantine removes key from the quarantine kept at path, or every
// entry when key is empty, and returns how many it removed. A damaged file
// is moved aside first and moved names where; clearing every entry of a
// damaged file is then done. A running Guard on the same file reads the
// change at its next check (RES-G3).
func ClearQuarantine(path, key string) (removed int, moved string, err error) {
	if path == "" {
		return 0, "", errors.New("gpufault: no quarantine file")
	}
	g, err := New(Options{State: path})
	if err != nil {
		return 0, "", err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	moved = g.damaged
	if g.stateRefusal != nil {
		return 0, moved, g.stateRefusal
	}
	for k := range g.quarantine {
		if key == "" || k == key {
			delete(g.quarantine, k)
			removed++
		}
	}
	if removed == 0 {
		return 0, moved, nil
	}
	return removed, moved, g.saveLocked()
}
