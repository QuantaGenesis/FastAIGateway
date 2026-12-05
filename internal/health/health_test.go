package health

import (
	"math"
	"testing"
)

func TestAuthCooldownDoublesAcrossExpiries(t *testing.T) {
	var k KeyHealth
	now := int64(1_000)
	for i, want := range []int64{30_000, 60_000, 120_000, 240_000, 480_000, 960_000} {
		status := []int{401, 403}[i%2]
		k.Apply(Outcome{Status: status}, now)
		if got := k.CooldownRemaining(now); got != want {
			t.Fatalf("after failure %d (%d), cooldown = %d ms, want %d", i+1, status, got, want)
		}
		now += want
		if k.Cooled(now) {
			t.Fatal("key still cooling at its deadline")
		}
	}
	k.Apply(Outcome{OK: true, Status: 200}, now)
	k.Apply(Outcome{Status: 403}, now)
	if got := k.CooldownRemaining(now); got != 30_000 {
		t.Fatalf("first failure after success cooled for %d ms", got)
	}
}

func TestAuthCooldownDoesNotOverflow(t *testing.T) {
	var k KeyHealth
	const now = 1_000
	for range 100 {
		k.Apply(Outcome{Status: 401}, now)
	}
	if got := k.CooldownRemaining(now); got != math.MaxInt64-now {
		t.Fatalf("cooldown overflowed after repeated failures: %d ms", got)
	}
}
