package service

import (
	"context"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

type stubConflictRepo struct {
	interfaces.InferenceRepository
	links     []*types.WikiInferredLink
	shaWrites map[string]string
	conflicts []string
	// assoc mirrors wiki_inference_run_links: run -> edge ids.
	assoc map[string]map[int64]bool
}

func (r *stubConflictRepo) associated(runID string, id int64) bool {
	return r.assoc[runID][id]
}

func (r *stubConflictRepo) alreadyAssociated(id int64) bool {
	for _, mine := range r.assoc {
		if mine[id] {
			return true
		}
	}
	return false
}

func (r *stubConflictRepo) LinkRunEdges(_ context.Context, runID string, linkIDs []int64) error {
	if r.assoc[runID] == nil {
		r.assoc[runID] = map[int64]bool{}
	}
	for _, id := range linkIDs {
		r.assoc[runID][id] = true
	}
	return nil
}

func (r *stubConflictRepo) ListAppliedByRunSource(
	_ context.Context, _, runID, sourceSlug string,
) ([]*types.WikiInferredLink, error) {
	out := make([]*types.WikiInferredLink, 0, len(r.links))
	for _, link := range r.links {
		if link.SourceSlug == sourceSlug &&
			link.Status == types.WikiInferredLinkApplied &&
			r.associated(runID, link.ID) {
			out = append(out, link)
		}
	}
	return out, nil
}

func (r *stubConflictRepo) ListLinksByRun(
	_ context.Context, _, runID string,
) ([]*types.WikiInferredLink, error) {
	out := make([]*types.WikiInferredLink, 0, len(r.links))
	for _, link := range r.links {
		if r.associated(runID, link.ID) {
			out = append(out, link)
		}
	}
	return out, nil
}

func (r *stubConflictRepo) ListAppliedForSlugs(
	_ context.Context, _ string, slugs []string,
) ([]*types.WikiInferredLink, error) {
	out := make([]*types.WikiInferredLink, 0, len(r.links))
	for _, link := range r.links {
		if link.Status != types.WikiInferredLinkApplied {
			continue
		}
		for _, slug := range slugs {
			if link.SourceSlug == slug || link.TargetSlug == slug {
				out = append(out, link)
				break
			}
		}
	}
	return out, nil
}

func (r *stubConflictRepo) MarkLinksStatus(
	_ context.Context, _ string, edgeIDs []int64, status string,
) (int64, error) {
	wanted := make(map[int64]bool, len(edgeIDs))
	for _, id := range edgeIDs {
		wanted[id] = true
	}
	var affected int64
	for _, link := range r.links {
		if wanted[link.ID] && link.Status != status {
			link.Status = status
			affected++
		}
	}
	return affected, nil
}

func (r *stubConflictRepo) DeleteRunLinks(
	_ context.Context, runID string, edgeIDs []int64,
) (int64, error) {
	wanted := make(map[int64]bool, len(edgeIDs))
	for _, id := range edgeIDs {
		wanted[id] = true
	}
	var affected int64
	for id := range r.assoc[runID] {
		if len(edgeIDs) == 0 || wanted[id] {
			delete(r.assoc[runID], id)
			affected++
		}
	}
	return affected, nil
}

func (r *stubConflictRepo) DeleteOrphanLinks(
	_ context.Context, _ string, edgeIDs []int64,
) (int64, error) {
	wanted := make(map[int64]bool, len(edgeIDs))
	for _, id := range edgeIDs {
		wanted[id] = true
	}
	kept := make([]*types.WikiInferredLink, 0, len(r.links))
	var deleted int64
	for _, link := range r.links {
		if wanted[link.ID] && !r.alreadyAssociated(link.ID) {
			deleted++
			continue
		}
		kept = append(kept, link)
	}
	r.links = kept
	return deleted, nil
}

func (r *stubConflictRepo) UpdateContentBlockSHA(
	_ context.Context, _, sourceSlug, sha string,
) error {
	r.shaWrites[sourceSlug] = sha
	for _, link := range r.links {
		if link.SourceSlug == sourceSlug {
			link.ContentBlockSHA = sha
		}
	}
	return nil
}

func (r *stubConflictRepo) MarkContentConflict(
	_ context.Context, _, sourceSlug string,
) (int64, error) {
	r.conflicts = append(r.conflicts, sourceSlug)
	return 1, nil
}

func (r *stubConflictRepo) GetRun(
	_ context.Context, kbID, runID string,
) (*types.WikiInferenceRun, error) {
	return &types.WikiInferenceRun{ID: runID, KnowledgeBaseID: kbID}, nil
}

func (r *stubConflictRepo) UpdateRun(context.Context, *types.WikiInferenceRun) error {
	return nil
}

type stubConflictWiki struct {
	interfaces.WikiPageService
	page   *types.WikiPage
	writes int
}

func (w *stubConflictWiki) GetPageBySlug(
	context.Context, string, string,
) (*types.WikiPage, error) {
	return w.page, nil
}

func (w *stubConflictWiki) UpdateAutoLinkedContent(
	_ context.Context, page *types.WikiPage,
) error {
	w.writes++
	w.page = page
	return nil
}

func newConflictService(
	pageContent string, links []*types.WikiInferredLink,
) (*inferenceService, *stubConflictRepo, *stubConflictWiki) {
	repo := &stubConflictRepo{
		links:     links,
		shaWrites: map[string]string{},
		assoc:     map[string]map[int64]bool{},
	}
	for _, link := range links {
		if repo.assoc[link.RunID] == nil {
			repo.assoc[link.RunID] = map[int64]bool{}
		}
		repo.assoc[link.RunID][link.ID] = true
	}
	wiki := &stubConflictWiki{page: &types.WikiPage{Slug: "concept/rag", Content: pageContent}}
	svc := &inferenceService{
		cfg:  &config.Config{MCTS: &config.MCTSConfig{Enabled: true}},
		repo: repo,
		wiki: wiki,
	}
	return svc, repo, wiki
}

func appliedLink(runID string) *types.WikiInferredLink {
	return &types.WikiInferredLink{
		ID: 1, RunID: runID, KnowledgeBaseID: "kb-1",
		SourceSlug: "concept/rag", TargetSlug: "concept/embedding",
		RelationType: "related_to", Confidence: 0.9, JudgeSource: "llm",
		Status: types.WikiInferredLinkApplied,
	}
}

func TestContentBlockSHAIsStableAndSensitive(t *testing.T) {
	body := "- [[concept/embedding]] — 相关度 0.90（llm）"
	if first := contentBlockSHA(body); first == "" || first != contentBlockSHA(body) {
		t.Fatalf("hash is not stable: %q", first)
	}
	if contentBlockSHA(body) == contentBlockSHA(body+" (edited)") {
		t.Fatal("hash must change with the block body")
	}
}

func TestInferenceBlockBodyRoundTrip(t *testing.T) {
	body := "- [[concept/embedding]] — 相关度 0.90（llm）"
	content := upsertInferenceBlock("Intro.\n", "run-1", body)

	got, ok := inferenceBlockBody(content, "run-1")
	if !ok || got != body {
		t.Fatalf("body = %q, ok = %v", got, ok)
	}
	if _, ok := inferenceBlockBody(content, "run-2"); ok {
		t.Fatal("a different run must not see the block")
	}
}

func TestContentBlockWriteRecordsSHAAndIsIdempotent(t *testing.T) {
	link := appliedLink("run-1")
	svc, repo, wiki := newConflictService("Intro.\n", []*types.WikiInferredLink{link})

	if err := svc.syncContentBlock(context.Background(), "kb-1", "run-1", "concept/rag"); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if wiki.writes != 1 {
		t.Fatalf("writes = %d, want 1", wiki.writes)
	}
	wantSHA := contentBlockSHA(renderInferenceBlock(repo.links))
	if repo.shaWrites["concept/rag"] != wantSHA {
		t.Fatalf("sha = %q, want %q", repo.shaWrites["concept/rag"], wantSHA)
	}

	// Second pass sees its own hash and leaves the page alone.
	for _, l := range repo.links {
		l.ContentBlockSHA = wantSHA
	}
	if err := svc.syncContentBlock(context.Background(), "kb-1", "run-1", "concept/rag"); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if wiki.writes != 1 {
		t.Fatalf("second pass rewrote the page: %d", wiki.writes)
	}
}

func TestContentBlockConflictSkipsWriteAndFlagsReview(t *testing.T) {
	link := appliedLink("run-1")
	link.ContentBlockSHA = contentBlockSHA("- [[a]] old")
	content := "Intro.\n\n" + inferenceBlockHeading + "\n\n" +
		blockBegin("run-1") + "\n- [[b]] human edit\n" + blockEnd("run-1") + "\n"

	svc, repo, wiki := newConflictService(content, []*types.WikiInferredLink{link})
	if err := svc.syncContentBlock(context.Background(), "kb-1", "run-1", "concept/rag"); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if wiki.writes != 0 {
		t.Fatalf("conflicting page must not be written: %d", wiki.writes)
	}
	if wiki.page.Content != content {
		t.Fatalf("content changed: %q", wiki.page.Content)
	}
	if len(repo.conflicts) != 1 || repo.conflicts[0] != "concept/rag" {
		t.Fatalf("conflicts = %v", repo.conflicts)
	}
}

// A page merged from several run blocks stores one section hash after the
// KB-key migration; the first write must not treat it as a human edit.
func TestSectionSHAIsNotAConflictForMergedBlocks(t *testing.T) {
	link := appliedLink("run-1")
	body := renderInferenceBlock([]*types.WikiInferredLink{link})
	content := upsertInferenceBlock(
		upsertInferenceBlock("Intro.\n", "run-1", body), "run-2", body,
	)
	link.ContentBlockSHA = inferenceSectionSHA(content)

	svc, repo, wiki := newConflictService(content, []*types.WikiInferredLink{link})
	repo.assoc["run-2"] = map[int64]bool{link.ID: true}
	if err := svc.syncContentBlock(context.Background(), "kb-1", "run-1", "concept/rag"); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if len(repo.conflicts) != 0 {
		t.Fatalf("merged section flagged as conflict: %v", repo.conflicts)
	}
	if wiki.writes != 0 {
		t.Fatalf("unchanged section rewrote the page: %d", wiki.writes)
	}
}

// Hashes written before the upgrade hash a single run block; they must keep
// working until the section hash replaces them.
func TestLegacyBlockSHAStillMatches(t *testing.T) {
	link := appliedLink("run-1")
	body := renderInferenceBlock([]*types.WikiInferredLink{link})
	content := upsertInferenceBlock(
		upsertInferenceBlock("Intro.\n", "run-1", body), "run-2", body,
	)
	link.ContentBlockSHA = contentBlockSHA(body)

	svc, repo, _ := newConflictService(content, []*types.WikiInferredLink{link})
	repo.assoc["run-2"] = map[int64]bool{link.ID: true}
	if err := svc.syncContentBlock(context.Background(), "kb-1", "run-1", "concept/rag"); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if len(repo.conflicts) != 0 {
		t.Fatalf("legacy hash flagged as conflict: %v", repo.conflicts)
	}
	if repo.shaWrites["concept/rag"] != inferenceSectionSHA(content) {
		t.Fatalf("sha not upgraded: %q", repo.shaWrites["concept/rag"])
	}
}

func TestRevertConflictLeavesHumanEditInPlace(t *testing.T) {
	link := appliedLink("run-1")
	link.ContentBlockSHA = contentBlockSHA("- [[a]] old")
	edited := "Intro.\n\n" + inferenceBlockHeading + "\n\n" +
		blockBegin("run-1") + "\n- [[b]] human edit\n" + blockEnd("run-1") + "\n"

	svc, repo, wiki := newConflictService(edited, []*types.WikiInferredLink{link})
	if _, err := svc.RevertInferredLink(context.Background(), "kb-1", "run-1", nil); err != nil {
		t.Fatalf("revert: %v", err)
	}
	if wiki.writes != 0 {
		t.Fatalf("conflicting revert rewrote the page: %d", wiki.writes)
	}
	if wiki.page.Content != edited {
		t.Fatalf("content changed: %q", wiki.page.Content)
	}
	if len(repo.conflicts) != 1 || repo.conflicts[0] != "concept/rag" {
		t.Fatalf("conflicts = %v", repo.conflicts)
	}
	if !repo.associated("run-1", link.ID) {
		t.Fatal("a skipped revert must keep the run association")
	}
	if repo.links[0].Status != types.WikiInferredLinkApplied {
		t.Fatalf("a skipped revert must not change the edge: %q", repo.links[0].Status)
	}
}

func TestRevertWithoutConflictRemovesBlock(t *testing.T) {
	link := appliedLink("run-1")
	body := renderInferenceBlock([]*types.WikiInferredLink{link})
	content := upsertInferenceBlock("Intro.\n", "run-1", body)
	link.ContentBlockSHA = inferenceSectionSHA(content)

	svc, repo, wiki := newConflictService(content, []*types.WikiInferredLink{link})
	if _, err := svc.RevertInferredLink(context.Background(), "kb-1", "run-1", nil); err != nil {
		t.Fatalf("revert: %v", err)
	}
	if wiki.writes != 1 {
		t.Fatalf("writes = %d, want 1", wiki.writes)
	}
	if strings.Contains(wiki.page.Content, "mcts:inferred") {
		t.Fatalf("block left behind: %q", wiki.page.Content)
	}
	if repo.shaWrites["concept/rag"] != "" {
		t.Fatalf("sha not cleared: %q", repo.shaWrites["concept/rag"])
	}
	if len(repo.links) != 0 {
		t.Fatal("the last association must delete the edge")
	}
}

func TestRevertOneRunKeepsTheOtherRunsBlock(t *testing.T) {
	link := appliedLink("run-1")
	body := renderInferenceBlock([]*types.WikiInferredLink{link})
	content := upsertInferenceBlock(
		upsertInferenceBlock("Intro.\n", "run-1", body), "run-2", body,
	)
	link.ContentBlockSHA = inferenceSectionSHA(content)

	svc, repo, wiki := newConflictService(content, []*types.WikiInferredLink{link})
	repo.assoc["run-2"] = map[int64]bool{link.ID: true}
	if _, err := svc.RevertInferredLink(context.Background(), "kb-1", "run-1", nil); err != nil {
		t.Fatalf("revert: %v", err)
	}
	if strings.Contains(wiki.page.Content, blockBegin("run-1")) {
		t.Fatalf("run-1 block left behind: %q", wiki.page.Content)
	}
	if !strings.Contains(wiki.page.Content, blockBegin("run-2")) {
		t.Fatalf("run-2 block was removed: %q", wiki.page.Content)
	}
	if len(repo.links) != 1 {
		t.Fatal("an edge still held by another run must survive")
	}
	if repo.shaWrites["concept/rag"] != inferenceSectionSHA(wiki.page.Content) {
		t.Fatalf("sha not recomputed for the remaining section")
	}

	// Reverting the last holder deletes the edge and the section.
	if _, err := svc.RevertInferredLink(context.Background(), "kb-1", "run-2", nil); err != nil {
		t.Fatalf("second revert: %v", err)
	}
	if len(repo.links) != 0 {
		t.Fatal("the last association must delete the edge")
	}
	if strings.Contains(wiki.page.Content, "mcts:inferred") {
		t.Fatalf("section left behind: %q", wiki.page.Content)
	}
}
