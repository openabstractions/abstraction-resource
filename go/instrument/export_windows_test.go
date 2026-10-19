package instrument

import "testing"

// UseRecordedCard makes card:0 a recorded adapter for the scheduler tests in
// package instrument_test, until t ends.
func UseRecordedCard(t *testing.T, name string) { useRecordedCard(t, name) }
