package service

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestLeaseSaveCASKeepsInheritedWindowsAccess(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "leases.json")
	reference := filepath.Join(dir, "reference")
	if err := os.WriteFile(reference, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	security := func(path string) string {
		t.Helper()
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
			windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		return sd.String()
	}
	want := security(reference)
	writeLeaseFile(path, []byte("fixture"))
	for _, file := range []string{path, path + ".lock"} {
		if got := security(file); got != want {
			t.Fatalf("%s changed the inherited owner or access", filepath.Base(file))
		}
	}
}
