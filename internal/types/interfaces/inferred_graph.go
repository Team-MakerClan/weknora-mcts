package interfaces

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

// InferredGraphMirror mirrors applied Wiki-layer inferred edges into the
// retrieval graph. It is a narrow, optional capability: callers must treat
// every method as best-effort and must not fail a request when it errors.
type InferredGraphMirror interface {
	// UpsertInferredEdges writes the edges idempotently. Rewriting the same
	// edge must not create a second node or relationship.
	UpsertInferredEdges(ctx context.Context, kbID string, edges []types.InferredGraphEdge) error
	// DeleteInferredEdges removes exactly the mirrored edges of the given
	// identities (source slug, target slug, relation type).
	DeleteInferredEdges(ctx context.Context, kbID string, edges []types.InferredGraphEdge) error
	// DeleteInferredEdgesForPage removes every mirrored edge touching the
	// page slug and then drops mirror nodes left without relationships.
	DeleteInferredEdgesForPage(ctx context.Context, kbID, slug string) error
}
