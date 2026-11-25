package decider

import (
	"context"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

const noopReason = "decider_disabled"

// Noop is the decider used when decider.enabled=false. Every candidate is
// band=bypass, which is exactly the behaviour of a build without the gate.
type Noop struct {
	bypass atomic.Int64
}

var _ interfaces.KnowledgeDecider = (*Noop)(nil)

func NewNoop() *Noop { return &Noop{} }

func (n *Noop) Boot(context.Context) error { return nil }

func (n *Noop) ScoreBatch(
	_ context.Context, reqs []types.DeciderRequest,
) ([]types.DeciderScore, error) {
	out := make([]types.DeciderScore, len(reqs))
	for i, req := range reqs {
		out[i] = types.DeciderScore{ID: req.ID, Band: types.GateBandBypass, Degraded: true}
	}
	n.bypass.Add(int64(len(reqs)))
	return out, nil
}

func (n *Noop) Health(context.Context) types.DeciderHealth {
	return types.DeciderHealth{
		State:     types.DeciderStateStopped,
		Bypass:    true,
		LastError: noopReason,
	}
}

func (n *Noop) Status(ctx context.Context) types.DeciderStatus {
	bypassed := n.bypass.Load()
	return types.DeciderStatus{
		DeciderHealth: n.Health(ctx),
		Counters: types.DeciderCounters{
			Requests: bypassed,
			Bypass:   bypassed,
			Bands:    map[string]int64{types.GateBandBypass: bypassed},
		},
	}
}

func (n *Noop) Close(context.Context) error { return nil }
