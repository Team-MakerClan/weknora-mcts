package neo4j

import (
	"context"
	"fmt"
	"testing"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
	driver "github.com/neo4j/neo4j-go-driver/v6/neo4j"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// graphReadDriver/graphReadSession/graphReadTransaction record the statements a
// read path issues without a live Neo4j. The embedded interfaces keep every
// unconsumed method of the driver contract satisfied.
type graphReadDriver struct {
	driver.Driver
	session *graphReadSession
}

func (d *graphReadDriver) NewSession(context.Context, driver.SessionConfig) driver.Session {
	return d.session
}

type graphReadSession struct {
	driver.Session
	tx     *graphReadTransaction
	closed bool
}

func (s *graphReadSession) ExecuteRead(_ context.Context, work driver.ManagedTransactionWork,
	_ ...func(*driver.TransactionConfig),
) (any, error) {
	return work(s.tx)
}

func (s *graphReadSession) Close(context.Context) error {
	s.closed = true
	return nil
}

type graphReadTransaction struct {
	driver.ManagedTransaction
	queries []string
	params  []map[string]any
}

func (tx *graphReadTransaction) Run(_ context.Context, query string, params map[string]any) (driver.Result, error) {
	tx.queries = append(tx.queries, query)
	tx.params = append(tx.params, params)
	return &emptyGraphResult{}, nil
}

type emptyGraphResult struct{ driver.Result }

func (r *emptyGraphResult) Next(context.Context) bool { return false }
func (r *emptyGraphResult) Err() error                { return nil }

// legacyGraphSearchQuery is the statement the repository issued before
// mcts.mirror_expand_hops existed, transcribed verbatim (including tabs). The
// equality tests below pin it so a default (hops=1) deployment cannot drift.
func legacyGraphSearchQuery(labelExpr string) string {
	return fmt.Sprintf(`
		MATCH (n:%s)
		WHERE ANY(nodeText IN $nodes WHERE n.name CONTAINS nodeText)
		  AND EXISTS { (n)--() }
		WITH n,
		     CASE WHEN n.name IN $nodes THEN 0 ELSE 1 END AS seed_rank,
		     size(n.name) AS name_len,
		     n.name AS name
		ORDER BY seed_rank, coalesce(n.mirror, false), name_len, name, n.kg, elementId(n)
		LIMIT $maxSeedNodes
		WITH collect(n) AS seeds
		UNWIND range(0, size(seeds) - 1) AS seed_index
		WITH seeds[seed_index] AS n, seeds[0..seed_index] AS earlier_seeds, seed_index
		MATCH (n)-[r]-(m:%s)
		WHERE NOT m IN earlier_seeds
		WITH n, r, m, seed_index
		ORDER BY seed_index, coalesce(r.inferred, false), elementId(r)
		LIMIT $maxRows
		RETURN n, r, m
	`, labelExpr, labelExpr)
}

// TestGraphSearchCypherKeepsLegacyStatementExactly is the "hop count 1 is
// byte-identical" proof: base expansion keeps the native-first ordering and is
// unaffected by the hop switch.
func TestGraphSearchCypherKeepsLegacyStatementExactly(t *testing.T) {
	query, params := graphSearchCypher("ENTITY_kb", []string{"Acme"})
	require.Equal(t, legacyGraphSearchQuery("ENTITY_kb"), query)
	assert.Equal(t, map[string]interface{}{
		"nodes":        []string{"Acme"},
		"maxSeedNodes": graphSearchMaxSeedNodes,
		"maxRows":      graphSearchMaxRows,
	}, params)
}

func TestMirrorHopCypherStaysInsideMirrorLayer(t *testing.T) {
	query, params := mirrorHopCypher("ENTITY_kb", 3, []string{"Acme"}, 128)
	for _, want := range []string{
		"AND coalesce(n.mirror, false)",
		"*2..3",
		"ALL(rel IN rels WHERE coalesce(rel.inferred, false))",
		"ALL(x IN nodes(p)[1..-1] WHERE coalesce(x.mirror, false))",
		"AND coalesce(m.mirror, false)",
		"ORDER BY coalesce(r.confidence, 0.0) DESC, elementId(r)",
		"LIMIT $maxRows",
	} {
		assert.Contains(t, query, want)
	}
	// The first hop belongs to the base query; this one must never repeat it.
	assert.NotContains(t, query, "*1..")
	assert.Equal(t, 128, params["maxRows"])
	assert.Equal(t, graphSearchMaxSeedNodes, params["maxSeedNodes"])
	// Out-of-range values clamp, and the lower clamp never emits a 1-hop range.
	high, _ := mirrorHopCypher("ENTITY_kb", 99, nil, 1)
	assert.Contains(t, high, "*2..3")
	low, _ := mirrorHopCypher("ENTITY_kb", 1, nil, 1)
	assert.Contains(t, low, "*2..2")
}

// TestSearchNodeRunsMirrorHopQueryOnlyWhenEnabled pins the switch contract on
// the actual read path: with the default hop count exactly one statement runs,
// and it is the legacy one.
func TestSearchNodeRunsMirrorHopQueryOnlyWhenEnabled(t *testing.T) {
	for _, tc := range []struct {
		name  string
		opts  graphSearchOptions
		calls int
	}{
		{"default single hop", graphSearchOptions{expandHops: 1}, 1},
		{"two hops", graphSearchOptions{expandHops: 2}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &graphReadTransaction{}
			session := &graphReadSession{tx: tx}
			repo := &Neo4jRepository{
				driver: &graphReadDriver{session: session}, nodePrefix: "ENTITY", searchOpts: tc.opts,
			}
			graph, err := repo.SearchNode(
				context.Background(), types.NameSpace{KnowledgeBase: "kb"}, []string{"Acme"},
			)
			require.NoError(t, err)
			require.NotNil(t, graph)
			require.Len(t, tx.queries, tc.calls)
			assert.Equal(t, legacyGraphSearchQuery(repo.Label(types.NameSpace{KnowledgeBase: "kb"})), tx.queries[0])
			if tc.calls == 2 {
				assert.Contains(t, tx.queries[1], "*2..2")
			}
			assert.True(t, session.closed)
		})
	}
}

func TestNewNeo4jRepositoryReadsMirrorExpandHops(t *testing.T) {
	hops := 2
	cfg := &config.Config{MCTS: &config.MCTSConfig{Enabled: true, MirrorExpandHops: &hops}}
	repo := NewNeo4jRepository(nil, cfg).(*Neo4jRepository)
	assert.Equal(t, graphSearchOptions{expandHops: 2}, repo.searchOpts)

	plain := NewNeo4jRepository(nil, nil).(*Neo4jRepository)
	assert.Equal(t, graphSearchOptions{expandHops: 1}, plain.searchOpts)
}

func TestMergeGraphSearchDeduplicates(t *testing.T) {
	base := &types.GraphData{
		Node:     []*types.GraphNode{{ID: "a", Name: "A"}},
		Relation: []*types.GraphRelation{{ID: "r1"}},
	}
	extra := &types.GraphData{
		Node:     []*types.GraphNode{{ID: "a", Name: "A"}, {ID: "b", Name: "B"}},
		Relation: []*types.GraphRelation{{ID: "r1"}, {ID: "r2"}},
	}
	merged := mergeGraphSearch(base, extra)
	require.Len(t, merged.Node, 2)
	assert.Equal(t, "a", merged.Node[0].ID)
	assert.Equal(t, "b", merged.Node[1].ID)
	require.Len(t, merged.Relation, 2)
	assert.Equal(t, "r1", merged.Relation[0].ID)
	assert.Nil(t, mergeGraphSearch(nil, nil))
}
