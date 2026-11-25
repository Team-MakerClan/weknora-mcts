package neo4j

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	driver "github.com/neo4j/neo4j-go-driver/v6/neo4j"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mirrorDriver struct {
	driver.Driver
	session *mirrorSession
}

func (d *mirrorDriver) NewSession(context.Context, driver.SessionConfig) driver.Session {
	return d.session
}

type mirrorSession struct {
	driver.Session
	tx *mirrorTx
}

func (s *mirrorSession) ExecuteWrite(
	_ context.Context, work driver.ManagedTransactionWork, _ ...func(*driver.TransactionConfig),
) (any, error) {
	return work(s.tx)
}

func (s *mirrorSession) Close(context.Context) error { return nil }

type mirrorTx struct {
	driver.ManagedTransaction
	queries []string
	params  []map[string]any
}

func (tx *mirrorTx) Run(_ context.Context, query string, params map[string]any) (driver.Result, error) {
	tx.queries = append(tx.queries, query)
	tx.params = append(tx.params, params)
	return &mirrorResult{}, nil
}

type mirrorResult struct{ driver.Result }

func (r *mirrorResult) Consume(context.Context) (driver.ResultSummary, error) { return nil, nil }

func newMirrorForTest() (*inferredGraphMirror, *mirrorTx) {
	tx := &mirrorTx{}
	return &inferredGraphMirror{
		driver:     &mirrorDriver{session: &mirrorSession{tx: tx}},
		nodePrefix: "ENTITY",
		enabled:    true,
	}, tx
}

func testInferredEdge() types.InferredGraphEdge {
	return types.InferredGraphEdge{
		Source:       types.InferredGraphNode{Slug: "concept/a", Name: "A", Chunks: []string{"c1"}},
		Target:       types.InferredGraphNode{Slug: "concept/b", Name: "B", Chunks: []string{"c2"}},
		RelationType: "depends_on",
		RunID:        "run-1",
		Confidence:   0.91,
	}
}

// Replaying the same edge must produce the same MERGE statement and the same
// node/relationship identity, with the inferred attributes attached.
func TestUpsertInferredEdgesIsIdempotent(t *testing.T) {
	mirror, tx := newMirrorForTest()
	edge := testInferredEdge()

	require.NoError(t, mirror.UpsertInferredEdges(context.Background(), "kb-1", []types.InferredGraphEdge{edge}))
	require.NoError(t, mirror.UpsertInferredEdges(context.Background(), "kb-1", []types.InferredGraphEdge{edge}))

	require.Len(t, tx.queries, 2)
	assert.Equal(t, tx.queries[0], tx.queries[1], "same edge must use the same statement")
	assert.Contains(t, tx.queries[0], "apoc.merge.node")
	assert.Contains(t, tx.queries[0], "apoc.merge.relationship")
	// onCreate props are empty and the row props are applied afterwards, so a
	// replay refreshes the same node and relationship instead of duplicating.
	assert.Contains(t, tx.queries[0], "row.source_props, {}) YIELD node AS source")
	assert.Contains(t, tx.queries[0], "SET source += row.source_props")
	assert.Contains(t, tx.queries[0], "row.rel_props,\n\t\ttarget) YIELD rel")
	assert.Contains(t, tx.queries[0], "SET rel += row.rel_props")

	for _, params := range tx.params {
		assert.Equal(t, "kb-1", params["kb"])
		rows := params["rows"].([]map[string]any)
		require.Len(t, rows, 1)
		row := rows[0]
		assert.Equal(t, "concept/a", row["source_slug"])
		assert.Equal(t, "concept/b", row["target_slug"])
		assert.Equal(t, "depends_on", row["relation_type"])
		assert.Equal(t, []string{"ENTITYkb_1", "MCTSInferred"}, row["source_labels"])
		relProps := row["rel_props"].(map[string]any)
		assert.Equal(t, true, relProps["inferred"])
		assert.Equal(t, "run-1", relProps["run_id"])
		assert.Equal(t, 0.91, relProps["confidence"])
		nodeProps := row["source_props"].(map[string]any)
		assert.Equal(t, "A", nodeProps["name"])
		assert.Equal(t, true, nodeProps["mirror"])
		assert.Equal(t, []string{"c1"}, nodeProps["chunks"])
	}
}

func TestUpsertInferredEdgesSkipsIncompleteEdges(t *testing.T) {
	mirror, tx := newMirrorForTest()
	require.NoError(t, mirror.UpsertInferredEdges(context.Background(), "kb-1", []types.InferredGraphEdge{
		{Source: types.InferredGraphNode{Slug: "a"}},
	}))
	assert.Empty(t, tx.queries)
}

// The toggle is captured at construction, so a disabled mirror writes nothing
// even when a caller forgets to check the config.
func TestDisabledMirrorIsANoOp(t *testing.T) {
	tx := &mirrorTx{}
	mirror := &inferredGraphMirror{
		driver:     &mirrorDriver{session: &mirrorSession{tx: tx}},
		nodePrefix: "ENTITY",
		enabled:    false,
	}
	require.NoError(t, mirror.UpsertInferredEdges(
		context.Background(), "kb-1", []types.InferredGraphEdge{testInferredEdge()},
	))
	require.NoError(t, mirror.DeleteInferredEdgesForPage(context.Background(), "kb-1", "concept/a"))
	assert.Empty(t, tx.queries)
}

// A revert removes only the exact identity; the orphan sweep then drops nodes
// left without any relationship.
func TestDeleteInferredEdgesUsesExactIdentity(t *testing.T) {
	mirror, tx := newMirrorForTest()
	require.NoError(t, mirror.DeleteInferredEdges(
		context.Background(), "kb-1", []types.InferredGraphEdge{testInferredEdge()},
	))

	require.Len(t, tx.queries, 2)
	assert.Contains(t, tx.queries[0], "UNWIND $rows AS row")
	assert.Contains(t, tx.queries[0], "kg: $kb")
	assert.Contains(t, tx.queries[0], "type(r) = row.relation_type AND r.inferred = true")
	assert.Contains(t, tx.queries[1], "NOT EXISTS { (n)--() }")
	assert.Contains(t, tx.queries[1], "MCTSInferred")
	assert.Equal(t, []string{"concept/a", "concept/b"}, tx.params[1]["slugs"])
}

func TestDeleteInferredEdgesForPageDeletesAllTouchingEdges(t *testing.T) {
	mirror, tx := newMirrorForTest()
	require.NoError(t, mirror.DeleteInferredEdgesForPage(context.Background(), "kb-1", "concept/a"))

	require.Len(t, tx.queries, 2)
	assert.Contains(t, tx.queries[0], "MATCH (n:`ENTITYkb_1`:`MCTSInferred` {slug: $slug, kg: $kb})-[r]-(:`ENTITYkb_1`:`MCTSInferred`)")
	assert.Equal(t, "concept/a", tx.params[0]["slug"])
	assert.Contains(t, tx.queries[1], "NOT EXISTS { (n)--() }")
	assert.Equal(t, "kb-1", tx.params[1]["kb"])
}

func TestDeleteInferredEdgesForPageSkipsEmptySlug(t *testing.T) {
	mirror, tx := newMirrorForTest()
	require.NoError(t, mirror.DeleteInferredEdgesForPage(context.Background(), "kb-1", ""))
	assert.Empty(t, tx.queries)
}

// ENTITY_SEARCH must be able to tell a mirrored edge from an extracted one.
func TestDecodeGraphSearchResultFlagsInferredRelations(t *testing.T) {
	node := func(id, name string) driver.Node {
		return driver.Node{
			ElementId: id,
			Props:     map[string]any{"name": name, "kg": "doc", "chunks": []any{"c1"}},
		}
	}
	relation := func(id string, inferred bool) driver.Relationship {
		props := map[string]any{}
		if inferred {
			props["inferred"] = true
		}
		return driver.Relationship{
			ElementId: id, StartElementId: "n1", EndElementId: "n2",
			Type: "related_to", Props: props,
		}
	}
	result := &mirrorResultSet{records: []*driver.Record{
		{Keys: []string{"n", "r", "m"}, Values: []any{node("n1", "A"), relation("r1", false), node("n2", "B")}},
		{Keys: []string{"n", "r", "m"}, Values: []any{node("n1", "A"), relation("r2", true), node("n2", "C")}},
	}}

	graph, err := decodeGraphSearchResult(context.Background(), result)
	require.NoError(t, err)
	require.Len(t, graph.Relation, 2)
	assert.False(t, graph.Relation[0].Inferred)
	assert.True(t, graph.Relation[1].Inferred)
}

type mirrorResultSet struct {
	driver.Result
	records []*driver.Record
	index   int
}

func (r *mirrorResultSet) Next(context.Context) bool {
	if r.index >= len(r.records) {
		return false
	}
	r.index++
	return true
}

func (r *mirrorResultSet) Record() *driver.Record {
	if r.index == 0 {
		return nil
	}
	return r.records[r.index-1]
}

func (r *mirrorResultSet) Err() error { return nil }

func TestMirrorLabelExpressionIsQuotedAndHyphenFree(t *testing.T) {
	mirror := &inferredGraphMirror{nodePrefix: "ENTITY"}
	expr := mirror.labelExpr("kb-1")
	assert.Equal(t, "`ENTITYkb_1`:`MCTSInferred`", expr)
	assert.NotContains(t, expr, "-", "KB ids never reach the query unnormalised")
}
