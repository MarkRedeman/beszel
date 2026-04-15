//go:build !linux

package agent

import "fmt"

// intelEngineCounter is a stub for non-Linux platforms.
type intelEngineCounter struct {
	label string
}

// intelPerfReader is a stub for non-Linux platforms.
type intelPerfReader struct {
	counters []*intelEngineCounter
}

func discoverIntelPerfReader(driver, pciSlot string) (*intelPerfReader, error) {
	return nil, fmt.Errorf("perf_event_open not supported on this platform")
}

func (r *intelPerfReader) readEngineBusy() map[string]float64 { return nil }

func (r *intelPerfReader) Close() {}
