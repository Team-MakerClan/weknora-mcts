package service

import (
	"fmt"
	"strings"
	"testing"
)

func blockBegin(runID string) string { return fmt.Sprintf(inferenceBlockBegin, runID) }

func blockEnd(runID string) string { return fmt.Sprintf(inferenceBlockEnd, runID) }

func TestUpsertInferenceBlockCreatesSection(t *testing.T) {
	got := upsertInferenceBlock("Intro.\n", "run-1", "- [[a]] — x")

	if !strings.Contains(got, inferenceBlockHeading) {
		t.Fatalf("missing heading: %q", got)
	}
	if !strings.Contains(got, "Intro.") {
		t.Fatalf("existing content lost: %q", got)
	}
	if strings.Count(got, blockBegin("run-1")) != 1 || strings.Count(got, blockEnd("run-1")) != 1 {
		t.Fatalf("markers must appear once: %q", got)
	}
	if !strings.Contains(got, "- [[a]] — x") {
		t.Fatalf("body missing: %q", got)
	}
}

func TestUpsertInferenceBlockReplacesSameRunInPlace(t *testing.T) {
	first := upsertInferenceBlock("Intro.\n", "run-1", "- [[a]]")
	second := upsertInferenceBlock(first, "run-1", "- [[b]]")

	if strings.Count(second, blockBegin("run-1")) != 1 {
		t.Fatalf("duplicate blocks: %q", second)
	}
	if !strings.Contains(second, "[[b]]") || strings.Contains(second, "[[a]]") {
		t.Fatalf("body not replaced: %q", second)
	}
	if !strings.Contains(second, "Intro.") {
		t.Fatalf("existing content lost: %q", second)
	}
}

func TestUpsertInferenceBlockLeavesOutsideContentAndLaterSections(t *testing.T) {
	content := "Intro.\n\n" + inferenceBlockHeading + "\n\n" +
		blockBegin("run-1") + "\n- [[a]]\n" + blockEnd("run-1") + "\n\n" +
		"## Other\n\nTail.\n"

	got := upsertInferenceBlock(content, "run-1", "- [[c]]")

	if !strings.Contains(got, "## Other") || !strings.Contains(got, "Tail.") {
		t.Fatalf("outside section changed: %q", got)
	}
	if !strings.Contains(got, "[[c]]") || strings.Contains(got, "[[a]]") {
		t.Fatalf("block not replaced: %q", got)
	}
	if strings.Count(got, inferenceBlockHeading) != 1 {
		t.Fatalf("heading duplicated: %q", got)
	}
}

func TestUpsertInferenceBlockEmptyBodyRemovesLastSection(t *testing.T) {
	content := "Intro.\n\n" + inferenceBlockHeading + "\n\n" +
		blockBegin("run-1") + "\n- [[a]]\n" + blockEnd("run-1") + "\n"

	got := upsertInferenceBlock(content, "run-1", "")

	if strings.Contains(got, "mcts:inferred") {
		t.Fatalf("markers left: %q", got)
	}
	if strings.Contains(got, inferenceBlockHeading) {
		t.Fatalf("empty heading left: %q", got)
	}
	if !strings.Contains(got, "Intro.") {
		t.Fatalf("human content lost: %q", got)
	}
}

func TestUpsertInferenceBlockEmptyBodyKeepsOtherRuns(t *testing.T) {
	content := upsertInferenceBlock("Intro.\n", "run-1", "- [[a]]")
	content = upsertInferenceBlock(content, "run-2", "- [[b]]")

	got := upsertInferenceBlock(content, "run-1", "")

	if !strings.Contains(got, inferenceBlockHeading) {
		t.Fatalf("heading removed while run-2 remains: %q", got)
	}
	if strings.Contains(got, blockBegin("run-1")) || strings.Contains(got, "[[a]]") {
		t.Fatalf("run-1 block left: %q", got)
	}
	if !strings.Contains(got, blockBegin("run-2")) || !strings.Contains(got, "[[b]]") {
		t.Fatalf("run-2 block lost: %q", got)
	}
}
