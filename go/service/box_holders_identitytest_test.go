//go:build oa_identitytest

package service

import (
	"path/filepath"
	"testing"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/identitytest"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
)

// A boxed caller's narrowed Holders listing holds its box's claims and none of
// the instrument rows of its image, which any other process of that image may
// own. The same image run outside every box keeps today's listing.
func TestBoxedCallerReadsOnlyItsBoxRows(t *testing.T) {
	image := filepath.Join(t.TempDir(), "node.exe")
	user := func(box string) identity.User {
		u := identity.User{Kind: "windows", SID: "S-1-5-21-1-2-3-1001"}
		if box != "" {
			u.Container = identity.Container{Kind: "appcontainer", ID: "S-1-15-2-1-2-3-4-5-6-7", Box: box}
		}
		return u
	}
	peers := identitytest.New(t,
		identitytest.Facts{User: user(""), Path: image},
		identitytest.Facts{User: user("opencode/0123456789abcdef"), Path: image},
		identitytest.Facts{User: user("opencode/fedcba9876543210"), Path: image})
	boxA, boxB := "box:opencode/0123456789abcdef", "box:opencode/fedcba9876543210"
	rows := []wire.Holder{
		{Program: image, Amount: 1, Evidence: wire.EvidenceVerified},
		{Program: boxA, Amount: 2, Evidence: wire.EvidenceClaimed},
		{Program: boxB, Amount: 3, Evidence: wire.EvidenceClaimed},
		{Program: filepath.Join(t.TempDir(), "other.exe"), Amount: 4, Evidence: wire.EvidenceVerified},
	}
	for i, want := range []struct {
		program, image string
		amounts        []int64
	}{
		{identity.CanonicalProgramPath(image), identity.CanonicalProgramPath(image), []int64{1}},
		{boxA, "", []int64{2}},
		{boxB, "", []int64{3}},
	} {
		program, img, err := callerPrograms(peers[i])
		if err != nil || program != want.program || img != want.image {
			t.Fatalf("caller %d programs = %q %q %v", i, program, img, err)
		}
		kept := own(rows, program, img)
		if len(kept) != len(want.amounts) {
			t.Fatalf("caller %d kept %+v", i, kept)
		}
		for j, row := range kept {
			if row.Amount != want.amounts[j] {
				t.Fatalf("caller %d kept %+v", i, kept)
			}
		}
	}
}
