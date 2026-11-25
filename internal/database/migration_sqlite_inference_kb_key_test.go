package database

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSQLiteInferenceKBKeyMigration covers 000055: pre-existing per-run rows are
// merged into one KB-scoped row, the run -> edge associations keep both runs,
// and the switch back to the run-level key still works.
func TestSQLiteInferenceKBKeyMigration(t *testing.T) {
	repoRoot := sqliteRepoRoot(t)
	chdirAndRestore(t, copySQLiteMigrationsThrough(t, repoRoot, 54))
	dbPath := filepath.Join(t.TempDir(), "inference-kb-key.db")
	opts := MigrationOptions{SQLiteDBPath: dbPath}
	require.NoError(t, RunMigrationsWithOptions("sqlite3://unused", opts))

	db := openSQLiteDB(t, dbPath)
	_, err := db.Exec(`INSERT INTO wiki_inference_runs (id, tenant_id, knowledge_base_id, status)
		VALUES ('run-1', 1, 'kb-1', 'succeeded'), ('run-2', 1, 'kb-1', 'succeeded')`)
	require.NoError(t, err)

	const insertLink = `INSERT INTO wiki_inferred_links
		(run_id, tenant_id, knowledge_base_id, source_slug, target_slug, relation_type,
		 confidence, status, evidence)
		VALUES (?, 1, 'kb-1', 'concept/a', ?, 'related_to', ?, ?, ?)`
	_, err = db.Exec(insertLink, "run-1", "concept/b", 0.5, "pending_review",
		`[{"kind":"chunk","ref_id":"c1"}]`)
	require.NoError(t, err)
	_, err = db.Exec(insertLink, "run-2", "concept/b", 0.9, "applied",
		`[{"kind":"chunk","ref_id":"c2"}]`)
	require.NoError(t, err)
	_, err = db.Exec(insertLink, "run-2", "concept/c", 0.3, "weak", `[]`)
	require.NoError(t, err)

	var keeperID int64
	require.NoError(t, db.QueryRow(`SELECT MIN(id) FROM wiki_inferred_links
		WHERE source_slug = 'concept/a' AND target_slug = 'concept/b'`).Scan(&keeperID))

	chdirAndRestore(t, repoRoot)
	require.NoError(t, RunMigrationsWithOptions("sqlite3://unused", opts))

	var rows, runLinks int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM wiki_inferred_links
		WHERE source_slug = 'concept/a' AND target_slug = 'concept/b'`).Scan(&rows))
	require.Equal(t, 1, rows, "duplicate edges must be merged into one row")
	require.NoError(t, db.QueryRow(
		`SELECT COUNT(*) FROM wiki_inference_run_links WHERE link_id = ?`, keeperID,
	).Scan(&runLinks))
	require.Equal(t, 2, runLinks, "both runs must stay associated with the survivor")

	var confidence float64
	var status, evidence string
	require.NoError(t, db.QueryRow(`SELECT confidence, status, evidence FROM wiki_inferred_links
		WHERE id = ?`, keeperID).Scan(&confidence, &status, &evidence))
	require.InDelta(t, 0.9, confidence, 1e-9, "confidence takes the highest score")
	require.Equal(t, "applied", status, "status takes the strongest value")
	var merged []map[string]any
	require.NoError(t, json.Unmarshal([]byte(evidence), &merged))
	refs := map[string]bool{}
	for _, item := range merged {
		if ref, ok := item["ref_id"].(string); ok {
			refs[ref] = true
		}
	}
	require.True(t, refs["c1"] && refs["c2"], "evidence is merged: %s", evidence)

	_, err = db.Exec(insertLink, "run-3", "concept/b", 0.4, "proposed", `[]`)
	require.Error(t, err, "the unique key must be knowledge-base scoped")

	down, err := os.ReadFile(filepath.Join(repoRoot, "migrations", "sqlite", "000055_wiki_inference_kb_key.down.sql"))
	require.NoError(t, err)
	_, err = db.Exec(string(down))
	require.NoError(t, err)

	_, err = db.Exec(insertLink, "run-3", "concept/b", 0.4, "proposed", `[]`)
	require.NoError(t, err, "down must restore the run-level unique key")
	var hasRunLinks int
	require.NoError(t, db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'wiki_inference_run_links'`,
	).Scan(&hasRunLinks))
	require.Zero(t, hasRunLinks)
}
