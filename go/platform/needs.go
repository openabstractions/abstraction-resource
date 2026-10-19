package platform

import "errors"

// Notice follows one of the system's own needs for the memory a resident
// holds: the operating system's low-memory notice or its power-saving mode.
// C receives a value each time the need starts. Standing reports whether
// the need stands now, and it is false after Stop. Stop ends the watch.
// The watch waits on the operating system and runs no timer.
type Notice struct {
	C        <-chan struct{}
	Standing func() bool
	Stop     func()
}

// errNoNotice is the answer where the operating system offers no such
// notice to this program.
var errNoNotice = errors.New("the operating system offers no such notice")

// send delivers one notice without blocking: a notice not yet taken
// already says the need started.
func send(events chan struct{}) {
	select {
	case events <- struct{}{}:
	default:
	}
}
