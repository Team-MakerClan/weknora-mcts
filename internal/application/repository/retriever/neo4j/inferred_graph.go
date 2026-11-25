package neo4j

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

// inferredNodeLabel marks the KB-level inferred-entity mirrors. It sits next to
// the existing KB label, so ENTITY_SEARCH still finds them with the unchanged
// `MATCH (n:ENTITY<kb>)` seed query, while a second label keeps them
// distinguishable from extracted entities.
const inferredNodeLabel = "MCTSInferred"

// inferredGraphMirror writes applied Wiki-layer inferred edges into Neo4j.
//
// Inferred edges are KB-level slug pairs, while extracted nodes are keyed by
// (name, document id) and exist once per document. Connecting the two would
// have to guess which document instance to use and would mutate the extraction
// result. Instead every page gets its own mirror node in a dedicated namespace
// and edges only ever join mirror nodes; apoc.merge.relationship therefore
// never merges a mirror edge with an extracted one.
type inferredGraphMirror struct {
	driver     neo4j.Driver
	nodePrefix string
	enabled    bool
}

// NewInferredGraphMirror builds the mirror writer. It shares the label scheme
// of NewNeo4jRepository so both repositories address the same namespace. The
// mcts.neo4j_mirror_enabled switch is captured here so every caller, including
// the wiki page cleanup paths that do not read config, is a no-op when the
// feature is off.
func NewInferredGraphMirror(
	driver neo4j.Driver, cfg *config.Config,
) interfaces.InferredGraphMirror {
	return &inferredGraphMirror{
		driver:     driver,
		nodePrefix: "ENTITY",
		enabled:    cfg != nil && cfg.MCTS.Neo4jMirrorEnabledOr(),
	}
}

// active reports whether mirror writes are configured and possible.
func (m *inferredGraphMirror) active() bool {
	return m.enabled && m.driver != nil
}

// labels returns the label set of one KB mirror namespace. KB ids are data and
// may contain hyphens; _remove_hyphen keeps them valid unquoted labels, which
// matches the extraction writer.
func (m *inferredGraphMirror) labels(kbID string) []string {
	return []string{m.nodePrefix + _remove_hyphen(kbID), inferredNodeLabel}
}

// labelExpr is the backtick-quoted label expression used by MATCH clauses.
func (m *inferredGraphMirror) labelExpr(kbID string) string {
	labels := m.labels(kbID)
	for i, label := range labels {
		labels[i] = "`" + strings.ReplaceAll(label, "`", "``") + "`"
	}
	return strings.Join(labels, ":")
}

// UpsertInferredEdges writes the edges idempotently: nodes merge on
// (slug, kg) and relationships merge on their type, so replaying the same edge
// only refreshes its properties.
func (m *inferredGraphMirror) UpsertInferredEdges(
	ctx context.Context, kbID string, edges []types.InferredGraphEdge,
) error {
	if !m.active() {
		if m.driver == nil {
			logger.Warnf(ctx, "NOT SUPPORT RETRIEVE GRAPH")
		}
		return nil
	}
	rows := m.upsertRows(kbID, edges)
	if len(rows) == 0 {
		return nil
	}
	return m.write(ctx, func(tx neo4j.ManagedTransaction) error {
		result, err := tx.Run(ctx, inferredUpsertCypher, map[string]any{"kb": kbID, "rows": rows})
		if err != nil {
			return fmt.Errorf("failed to mirror inferred edges: %w", err)
		}
		if _, err := result.Consume(ctx); err != nil {
			return fmt.Errorf("failed to mirror inferred edges: %w", err)
		}
		return nil
	})
}

func (m *inferredGraphMirror) upsertRows(
	kbID string, edges []types.InferredGraphEdge,
) []map[string]any {
	now := time.Now().UTC()
	labels := m.labels(kbID)
	rows := make([]map[string]any, 0, len(edges))
	for _, edge := range edges {
		if edge.Source.Slug == "" || edge.Target.Slug == "" || edge.RelationType == "" {
			continue
		}
		rows = append(rows, map[string]any{
			"source_labels": labels,
			"target_labels": labels,
			"source_slug":   edge.Source.Slug,
			"target_slug":   edge.Target.Slug,
			"source_props":  inferredNodeProps(edge.Source, now),
			"target_props":  inferredNodeProps(edge.Target, now),
			"relation_type": edge.RelationType,
			"rel_props": map[string]any{
				"inferred":      true,
				"run_id":        edge.RunID,
				"confidence":    edge.Confidence,
				"mcts_relation": edge.RelationType,
				"updated_at":    now,
			},
		})
	}
	return rows
}

// inferredNodeProps carries the page title and cited chunks onto the mirror
// node. The chunks are what makes a mirrored hit return evidence from
// ENTITY_SEARCH.
func inferredNodeProps(node types.InferredGraphNode, now time.Time) map[string]any {
	name := node.Name
	if name == "" {
		name = node.Slug
	}
	// Keep an empty list instead of null: `SET n += {chunks: null}` would
	// remove the property rather than clear it.
	chunks := node.Chunks
	if chunks == nil {
		chunks = []string{}
	}
	return map[string]any{
		"name":       name,
		"chunks":     chunks,
		"mirror":     true,
		"updated_at": now,
	}
}

// inferredUpsertCypher merges on the mirror identity and then refreshes the
// properties, so replaying an edge updates it instead of duplicating it. It
// uses the same five-argument apoc.merge.relationship form as AddGraph for
// compatibility with the APOC version this service ships.
const inferredUpsertCypher = `
	UNWIND $rows AS row
	CALL apoc.merge.node(row.source_labels, {slug: row.source_slug, kg: $kb},
		row.source_props, {}) YIELD node AS source
	SET source += row.source_props
	CALL apoc.merge.node(row.target_labels, {slug: row.target_slug, kg: $kb},
		row.target_props, {}) YIELD node AS target
	SET target += row.target_props
	CALL apoc.merge.relationship(source, row.relation_type, {}, row.rel_props,
		target) YIELD rel
	SET rel += row.rel_props
	RETURN distinct 'done' AS result
`

// DeleteInferredEdges removes exactly the mirrored identities. Both endpoints
// and the relation type are matched, so reverting one edge cannot remove a
// sibling edge that a still-applied run keeps.
func (m *inferredGraphMirror) DeleteInferredEdges(
	ctx context.Context, kbID string, edges []types.InferredGraphEdge,
) error {
	if !m.active() {
		if m.driver == nil {
			logger.Warnf(ctx, "NOT SUPPORT RETRIEVE GRAPH")
		}
		return nil
	}
	rows := m.deleteRows(edges)
	if len(rows) == 0 {
		return nil
	}
	label := m.labelExpr(kbID)
	return m.write(ctx, func(tx neo4j.ManagedTransaction) error {
		if err := m.runAndConsume(ctx, tx,
			`UNWIND $rows AS row
			MATCH (source:`+label+` {slug: row.source_slug, kg: $kb})`+
				`-[r]->`+
				`(target:`+label+` {slug: row.target_slug, kg: $kb})
			WHERE type(r) = row.relation_type AND r.inferred = true
			DELETE r
			RETURN distinct 'done'`,
			map[string]any{"kb": kbID, "rows": rows},
		); err != nil {
			return fmt.Errorf("failed to delete mirrored inferred edges: %w", err)
		}
		return m.deleteOrphanNodes(ctx, tx, label, kbID, rows)
	})
}

func (m *inferredGraphMirror) deleteRows(edges []types.InferredGraphEdge) []map[string]any {
	rows := make([]map[string]any, 0, len(edges))
	for _, edge := range edges {
		if edge.Source.Slug == "" || edge.Target.Slug == "" || edge.RelationType == "" {
			continue
		}
		rows = append(rows, map[string]any{
			"source_slug":   edge.Source.Slug,
			"target_slug":   edge.Target.Slug,
			"relation_type": edge.RelationType,
		})
	}
	return rows
}

// DeleteInferredEdgesForPage removes every mirror edge that touches the page
// and then drops the mirror nodes left without relationships. An isolated
// mirror node would otherwise stay in the graph (ENTITY_SEARCH filters it out,
// but nothing would ever remove it).
func (m *inferredGraphMirror) DeleteInferredEdgesForPage(
	ctx context.Context, kbID, slug string,
) error {
	if !m.active() {
		if m.driver == nil {
			logger.Warnf(ctx, "NOT SUPPORT RETRIEVE GRAPH")
		}
		return nil
	}
	if slug == "" {
		return nil
	}
	label := m.labelExpr(kbID)
	return m.write(ctx, func(tx neo4j.ManagedTransaction) error {
		if err := m.runAndConsume(ctx, tx,
			`MATCH (n:`+label+` {slug: $slug, kg: $kb})-[r]-(:`+label+`)
			DELETE r
			RETURN distinct 'done'`,
			map[string]any{"kb": kbID, "slug": slug},
		); err != nil {
			return fmt.Errorf("failed to delete mirrored inferred edges: %w", err)
		}
		return m.deleteIsolatedNodes(ctx, tx, label, kbID)
	})
}

// deleteOrphanNodes removes mirror nodes that lost their last relationship.
func (m *inferredGraphMirror) deleteOrphanNodes(
	ctx context.Context, tx neo4j.ManagedTransaction, label, kbID string, rows []map[string]any,
) error {
	slugs := make([]string, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		for _, key := range []string{"source_slug", "target_slug"} {
			slug, _ := row[key].(string)
			if slug != "" && !seen[slug] {
				seen[slug] = true
				slugs = append(slugs, slug)
			}
		}
	}
	if len(slugs) == 0 {
		return nil
	}
	if err := m.runAndConsume(ctx, tx,
		`UNWIND $slugs AS slug
		MATCH (n:`+label+` {slug: slug, kg: $kb})
		WHERE NOT EXISTS { (n)--() }
		DELETE n
		RETURN distinct 'done'`,
		map[string]any{"kb": kbID, "slugs": slugs},
	); err != nil {
		return fmt.Errorf("failed to delete orphan mirror nodes: %w", err)
	}
	return nil
}

// deleteIsolatedNodes sweeps mirror nodes of the KB that no longer have any
// relationship. Scoped by the mirror label, so extracted nodes are untouched.
func (m *inferredGraphMirror) deleteIsolatedNodes(
	ctx context.Context, tx neo4j.ManagedTransaction, label, kbID string,
) error {
	if err := m.runAndConsume(ctx, tx,
		`MATCH (n:`+label+` {kg: $kb})
		WHERE NOT EXISTS { (n)--() }
		DELETE n
		RETURN distinct 'done'`,
		map[string]any{"kb": kbID},
	); err != nil {
		return fmt.Errorf("failed to delete isolated mirror nodes: %w", err)
	}
	return nil
}

func (m *inferredGraphMirror) runAndConsume(
	ctx context.Context, tx neo4j.ManagedTransaction, query string, params map[string]any,
) error {
	result, err := tx.Run(ctx, query, params)
	if err != nil {
		return err
	}
	_, err = result.Consume(ctx)
	return err
}

func (m *inferredGraphMirror) write(
	ctx context.Context, work func(neo4j.ManagedTransaction) error,
) error {
	session := m.driver.NewSession(ctx, neo4j.SessionConfig{AccessMode: neo4j.AccessModeWrite})
	defer session.Close(ctx)
	if _, err := session.ExecuteWrite(ctx, func(tx neo4j.ManagedTransaction) (any, error) {
		return nil, work(tx)
	}); err != nil {
		logger.Errorf(ctx, "failed to mirror inferred edges: %v", err)
		return err
	}
	return nil
}
