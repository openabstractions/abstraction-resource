//go:build windows

package platform

import "testing"

func TestWatchResumeRegistersAndStops(t *testing.T) {
	events, stop, err := WatchResume()
	if err != nil {
		t.Fatal(err)
	}
	if events == nil {
		t.Fatal("no resume channel")
	}
	stop()
	stop()
}
