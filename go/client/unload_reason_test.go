package client

import "testing"

// An explicit unload's reason round-trips through the one helper, whose
// split is at the first space so a program path keeps its own spaces; a
// plain program path is an Acquire's yield request.
func TestUnloadReasonRoundTripsAndAPlainPathIsAnAcquire(t *testing.T) {
	program := `C:\Program Files\App\app.exe`
	for _, person := range []bool{true, false} {
		reason := UnloadReason(person, program)
		cause, got, ok := ParseUnloadReason(reason)
		want := ReasonAppUnload
		if person {
			want = ReasonPersonUnload
		}
		if !ok || cause != want || got != program {
			t.Fatalf("%q read as %q %q %t", reason, cause, got, ok)
		}
	}
	if reason := UnloadReason(true, program); reason != `unload:person C:\Program Files\App\app.exe` {
		t.Fatalf("reason %q", reason)
	}
	for _, plain := range []string{program, `/Applications/My App.app/Contents/MacOS/app`, "unload:person", "unload:other C:\\app.exe"} {
		if cause, got, ok := ParseUnloadReason(plain); ok {
			t.Fatalf("%q read as an unload: %q %q", plain, cause, got)
		}
	}
}
