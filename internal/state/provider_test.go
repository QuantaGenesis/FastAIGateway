package state

import "testing"

func TestProviderCapacityAndRecovery(t *testing.T) {
	var gate ProviderState
	now := int64(1234)
	if ok, _ := gate.Acquire(1, now); !ok {
		t.Fatal("first admission rejected")
	}
	if ok, _ := gate.Acquire(1, now); ok {
		t.Fatal("second admission exceeded capacity")
	}
	gate.Release(false, true, false, now)
	for range 5 {
		ok, p := gate.Acquire(1, now)
		if !ok || p {
			t.Fatal("premature cooldown")
		}
		gate.Release(p, true, true, now)
	}
	if ok, _ := gate.Acquire(1, now); ok {
		t.Fatal("open provider accepted traffic")
	}
	later := now + 10000
	ok, probe := gate.Acquire(10, later)
	if !ok || !probe {
		t.Fatal("missing recovery probe")
	}
	if ok, _ := gate.Acquire(10, later); ok {
		t.Fatal("multiple probes")
	}
	gate.Release(probe, true, false, later)
	if ok, probe := gate.Acquire(1, later); !ok || probe {
		t.Fatal("provider failed to recover")
	}
}
