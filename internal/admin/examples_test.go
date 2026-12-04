package admin

import (
	"slices"
	"testing"

	"fastgateway/internal/state"
)

func TestExampleModelNames(t *testing.T) {
	steps := []*state.Step{{Model: &state.Model{Name: "vendor-chat"}}}
	exact := &state.Combo{ID: 1, Serves: "chat", Steps: steps}
	wild := &state.Combo{ID: 2, Serves: "vendor-*", Steps: steps}
	alias := &state.Combo{ID: 3, Serves: "team-*", Steps: steps}
	snap := &state.Snapshot{
		Combos:         map[int64]*state.Combo{1: exact, 2: wild, 3: alias},
		CombosByServes: map[string][]*state.Combo{"chat": {exact}},
		ComboPatterns:  []*state.Combo{wild, alias},
	}
	for _, tc := range []struct {
		name  string
		pin   int64
		allow map[string]bool
		want  []string
	}{
		{"unrestricted", 0, nil, []string{"chat", "team-example", "vendor-chat"}},
		{"allowlist filters missing routes", 0, map[string]bool{"unknown": true, "team-blue": true}, []string{"team-blue"}},
		{"unroutable", 0, map[string]bool{"missing": true}, nil},
		{"pinned", 3, nil, []string{"team-example"}},
		{"pinned accepts custom names", 1, map[string]bool{"private": true}, []string{"private"}},
		{"unavailable pin falls back", 99, map[string]bool{"chat": true, "unknown": true}, []string{"chat"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := exampleModelNames(snap, &state.Endpoint{DefaultComboID: tc.pin, AllowedModels: tc.allow})
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
