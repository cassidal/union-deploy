package hostinfo

import "testing"

func TestMemoryAndUnavailableCapacity(t *testing.T) {
	total, available := parseMemory("MemTotal: 2048 kB\nMemAvailable: 1024 kB\nSecret: not returned\n")
	if total == nil || *total != 2<<20 || available == nil || *available != 1<<20 {
		t.Fatal(total, available)
	}
	total, available = parseMemory("MemTotal: -1 kB\nMemAvailable: 9223372036854775807 kB")
	if total != nil || available != nil {
		t.Fatal("invalid counters accepted")
	}
	o := Observe("/nonexistent-union-stage11")
	if o.CPUs < 1 || o.StateFreeBytes != nil || len(o.Errors) == 0 || o.ObservedAt.IsZero() {
		t.Fatal(o)
	}
}
