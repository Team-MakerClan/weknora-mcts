package tools

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

// TestRaceWikiFirstStrongWikiCancelsChunk covers the wiki lane: the probe wins
// before the chunk search finishes, and the losing lane is cancelled instead of
// blocking the caller.
func TestRaceWikiFirstStrongWikiCancelsChunk(t *testing.T) {
	chunkStarted := make(chan struct{})
	chunkCancelled := make(chan struct{})
	outcome, used, result, err := RaceWikiFirst(context.Background(),
		func(context.Context) (WikiFirstOutcome, bool) {
			return WikiFirstOutcome{Lane: WikiLaneWiki, FallbackReason: WikiFallbackStrong}, true
		},
		func(ctx context.Context) (*types.ToolResult, error) {
			close(chunkStarted)
			<-ctx.Done()
			close(chunkCancelled)
			return nil, ctx.Err()
		},
	)
	if !used || outcome.Lane != WikiLaneWiki || result != nil || err != nil {
		t.Fatalf("used=%t outcome=%+v result=%+v err=%v", used, outcome, result, err)
	}
	select {
	case <-chunkStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("chunk search never started")
	}
	select {
	case <-chunkCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("chunk context was not cancelled after the strong wiki hit")
	}
}

// TestRaceWikiFirstWeakWikiReturnsChunk covers the chunk lane: a non-strong
// probe result lets the chunk search finish and answer.
func TestRaceWikiFirstWeakWikiReturnsChunk(t *testing.T) {
	var chunkRan atomic.Bool
	outcome, used, result, err := RaceWikiFirst(context.Background(),
		func(context.Context) (WikiFirstOutcome, bool) {
			// Give the chunk lane a chance to run first so this test fails if
			// the helper serialized the two calls.
			time.Sleep(10 * time.Millisecond)
			return WikiFirstOutcome{Lane: WikiLaneChunkFallback, FallbackReason: WikiFallbackWeak}, true
		},
		func(context.Context) (*types.ToolResult, error) {
			chunkRan.Store(true)
			return &types.ToolResult{Success: true, Output: "chunk", Data: map[string]any{"count": 1}}, nil
		},
	)
	if !chunkRan.Load() {
		t.Fatal("chunk search did not run")
	}
	if !used || outcome.FallbackReason != WikiFallbackWeak || result == nil || result.Output != "chunk" || err != nil {
		t.Fatalf("used=%t outcome=%+v result=%+v err=%v", used, outcome, result, err)
	}
}

// TestRaceWikiFirstProbeUnusedStillReturnsChunk covers the no-wiki branch: when
// the probe declines (for example probe_once_per_turn already ran), the chunk
// result is still returned unchanged.
func TestRaceWikiFirstProbeUnusedStillReturnsChunk(t *testing.T) {
	outcome, used, result, err := RaceWikiFirst(context.Background(),
		func(context.Context) (WikiFirstOutcome, bool) { return WikiFirstOutcome{}, false },
		func(context.Context) (*types.ToolResult, error) {
			return &types.ToolResult{Success: true, Output: "chunk"}, nil
		},
	)
	if used || outcome.Lane != "" || result == nil || result.Output != "chunk" || err != nil {
		t.Fatalf("used=%t outcome=%+v result=%+v err=%v", used, outcome, result, err)
	}
}

// TestRaceWikiFirstChunkPanicIsContained keeps a panicking retrieval adapter
// from taking down the process: the failure is reported like a normal search
// error and the buffered channel never blocks.
func TestRaceWikiFirstChunkPanicIsContained(t *testing.T) {
	outcome, used, result, err := RaceWikiFirst(context.Background(),
		func(context.Context) (WikiFirstOutcome, bool) { return WikiFirstOutcome{}, false },
		func(context.Context) (*types.ToolResult, error) {
			panic("boom")
		},
	)
	if used || outcome.Lane != "" {
		t.Fatalf("used=%t outcome=%+v", used, outcome)
	}
	if err == nil || result == nil || result.Success {
		t.Fatalf("panic must surface as a failed chunk result, got result=%+v err=%v", result, err)
	}
}
