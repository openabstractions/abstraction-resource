package gpufault

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func holdQuarantine(t *testing.T, path string, access, share uint32) *os.File {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, access, share, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	file := os.NewFile(uintptr(handle), path)
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	return file
}

func TestQuarantineCASReplaceWhileReaderSharesDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), QuarantineFile)
	var reports []error
	guard, err := New(Options{State: path, OnError: func(err error) { reports = append(reports, err) }})
	if err != nil {
		t.Fatal(err)
	}
	fp := Fingerprint{Model: "fixture", Engine: "fixture", Shape: "1"}
	guard.Failed(fp)
	prior, err := os.ReadFile(path)
	if err != nil || len(reports) != 0 {
		t.Fatalf("seed did not persist: %v, %v", err, reports)
	}
	held := holdQuarantine(t, path, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE)
	if got := guard.Failed(fp); got.Strikes != 2 || len(reports) != 0 {
		t.Fatalf("replacement while scanner held the prior record: %+v, %v", got, reports)
	}
	old := make([]byte, len(prior))
	if _, err := held.ReadAt(old, 0); err != nil || !bytes.Equal(old, prior) {
		t.Fatalf("replacement changed the held generation: %q, %v", old, err)
	}
	opened, err := New(Options{State: path})
	if err != nil {
		t.Fatal(err)
	}
	if entries := opened.Quarantined(); len(entries) != 1 || entries[0].Key != fp.Key() || entries[0].Strikes != 2 {
		t.Fatalf("restart did not read the new record: %+v", entries)
	}
}

func TestQuarantineSaveReportsPersistentSharingDenial(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, QuarantineFile)
	var reports []error
	guard, err := New(Options{State: path, OnError: func(err error) { reports = append(reports, err) }})
	if err != nil {
		t.Fatal(err)
	}
	fp := Fingerprint{Model: "fixture", Engine: "fixture", Shape: "1"}
	guard.Failed(fp)
	prior, err := os.ReadFile(path)
	if err != nil || len(reports) != 0 {
		t.Fatalf("seed did not persist: %v, %v", err, reports)
	}
	holdQuarantine(t, path, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
	if got := guard.Failed(fp); got.Strikes != 2 {
		t.Fatalf("in-memory quarantine changed semantics: %+v", got)
	}
	if len(reports) != 1 || !(errors.Is(reports[0], windows.ERROR_SHARING_VIOLATION) || errors.Is(reports[0], windows.ERROR_ACCESS_DENIED)) {
		t.Fatalf("expected a single reported refusal: %v", reports)
	}
	if entries := guard.Quarantined(); len(entries) != 1 || entries[0].Strikes != 2 {
		t.Fatalf("unchanged disk content discarded the newer strikes: %+v", entries)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, prior) {
		t.Fatalf("denied replacement changed durable state: %q, %v", got, err)
	}
	if leaves, err := os.ReadDir(dir); err != nil || len(leaves) != 2 || leaves[0].Name() != QuarantineFile || leaves[1].Name() != QuarantineFile+".lock" {
		t.Fatalf("denied replacement left temporary state: %v, %v", leaves, err)
	}
}

func TestQuarantineReadAndRefreshShareDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), QuarantineFile)
	writer, err := New(Options{State: path})
	if err != nil {
		t.Fatal(err)
	}
	fp := Fingerprint{Model: "fixture", Engine: "fixture", Shape: "1"}
	writer.Failed(fp)
	var opened *Guard
	for _, test := range []struct {
		name string
		want int
	}{{"initial", 1}, {"refresh", 2}} {
		t.Run(test.name, func(t *testing.T) {
			holdQuarantine(t, path, windows.GENERIC_READ|windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE)
			plain, err := os.Open(path)
			if plain != nil {
				plain.Close()
			}
			if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
				t.Fatalf("the old read open did not distinguish the fixture: %v", err)
			}
			if opened == nil {
				opened, err = New(Options{State: path})
				if err != nil {
					t.Fatal(err)
				}
				if entry := opened.quarantine[fp.Key()]; entry == nil || entry.Strikes != 1 {
					t.Fatalf("initial CAS read did not return the held record: %+v", entry)
				}
			}
			if entries := opened.Quarantined(); len(entries) != 1 || entries[0].Key != fp.Key() || entries[0].Strikes != test.want {
				t.Fatalf("want strike %d on the persisted entry, got %+v", test.want, entries)
			}
		})
		if test.want == 1 {
			writer.Failed(fp)
		}
	}
}
