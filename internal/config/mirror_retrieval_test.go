package config

import (
	"strings"
	"testing"
)

func TestMirrorExpandHopsOrDefaultsAndClamps(t *testing.T) {
	var nilCfg *MCTSConfig
	if got := nilCfg.MirrorExpandHopsOr(); got != 1 {
		t.Errorf("nil config hops = %d, want 1", got)
	}
	if got := (&MCTSConfig{}).MirrorExpandHopsOr(); got != 1 {
		t.Errorf("unset hops = %d, want 1", got)
	}
	for _, tc := range []struct {
		in, want int
	}{
		{0, 1}, {1, 1}, {2, 2}, {3, 3}, {4, 3}, {-1, 1},
	} {
		hops := tc.in
		if got := (&MCTSConfig{MirrorExpandHops: &hops}).MirrorExpandHopsOr(); got != tc.want {
			t.Errorf("hops %d = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestValidateConfigMirrorExpandHopsRange(t *testing.T) {
	for _, tc := range []struct {
		hops    int
		wantErr bool
	}{
		{1, false}, {2, false}, {3, false}, {0, true}, {4, true},
	} {
		hops := tc.hops
		err := ValidateConfig(&Config{MCTS: &MCTSConfig{MirrorExpandHops: &hops}})
		got := err != nil && strings.Contains(err.Error(), "mcts.mirror_expand_hops")
		if got != tc.wantErr {
			t.Errorf("hops %d: got mirror_expand_hops error = %v, want %v (err=%v)",
				tc.hops, got, tc.wantErr, err)
		}
	}
}
