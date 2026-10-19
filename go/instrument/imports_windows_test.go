package instrument

import "testing"

// The 2b measurement's fact (research/loans-2b/README.md): Windows' GPU
// process counters count an imported allocation in the importer's figure
// too, and the lease book reads it to credit imported memory once
// (CONTRACT.md RES-L13).
func TestGPUCountersAttributeImportsToTheImporter(t *testing.T) {
	counters, ok := GPUCounters().(interface{ AttributesImports() bool })
	if !ok || !counters.AttributesImports() {
		t.Fatal("windows-gpu-counters lost its recorded import attribution")
	}
	if _, ok := None().(interface{ AttributesImports() bool }); ok {
		t.Fatal("an instrument without a measurement records import attribution")
	}
}
