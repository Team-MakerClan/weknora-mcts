package service

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
)

const (
	inferenceBlockHeading = "## 推断关联"
	inferenceBlockBegin   = "<!-- mcts:inferred run=%s start -->"
	inferenceBlockEnd     = "<!-- mcts:inferred run=%s end -->"
)

// inferenceBlockPattern matches every rendered block regardless of run.
var inferenceBlockPattern = regexp.MustCompile(
	`(?s)<!-- mcts:inferred run=[^\s]+ start -->(.*?)<!-- mcts:inferred run=[^\s]+ end -->`,
)

// renderInferenceBlock renders the body of one run block. Every line starts
// with a legal [[slug]] link so parseOutLinks keeps out_links/in_links in sync.
func renderInferenceBlock(links []*types.WikiInferredLink) string {
	if len(links) == 0 {
		return ""
	}
	lines := make([]string, 0, len(links))
	for _, link := range links {
		if link == nil || link.TargetSlug == "" {
			continue
		}
		source := link.JudgeSource
		if source == "" {
			source = link.Source
		}
		if source == "" {
			source = "mcts"
		}
		lines = append(lines, fmt.Sprintf(
			"- [[%s]] — 相关度 %.2f（%s）", link.TargetSlug, link.Confidence, source,
		))
	}
	return strings.Join(lines, "\n")
}

// upsertInferenceBlock inserts or replaces the block owned by runID. An empty
// body removes the block. Content outside the markers is left untouched, which
// is what keeps human edits safe on revert.
func upsertInferenceBlock(content, runID, body string) string {
	begin := fmt.Sprintf(inferenceBlockBegin, runID)
	end := fmt.Sprintf(inferenceBlockEnd, runID)
	beginAt := strings.Index(content, begin)
	endAt := strings.Index(content, end)

	if beginAt >= 0 && endAt > beginAt {
		lineStart := strings.LastIndex(content[:beginAt], "\n") + 1
		lineEnd := endAt + len(end)
		if next := strings.Index(content[lineEnd:], "\n"); next >= 0 {
			lineEnd += next + 1
		} else {
			lineEnd = len(content)
		}
		if body == "" {
			trimmed := content[:lineStart] + content[lineEnd:]
			return pruneEmptyInferenceSection(collapseBlankLines(trimmed))
		}
		block := begin + "\n" + body + "\n" + end + "\n"
		return content[:lineStart] + block + content[lineEnd:]
	}

	if body == "" {
		return content
	}
	block := begin + "\n" + body + "\n" + end

	headingAt := strings.Index(content, inferenceBlockHeading)
	if headingAt < 0 {
		base := strings.TrimRight(content, "\n")
		if base == "" {
			return inferenceBlockHeading + "\n\n" + block + "\n"
		}
		return base + "\n\n" + inferenceBlockHeading + "\n\n" + block + "\n"
	}
	sectionStart := headingAt + len(inferenceBlockHeading)
	if idx := strings.Index(content[sectionStart:], "\n## "); idx >= 0 {
		insertAt := sectionStart + idx
		return content[:insertAt] + "\n\n" + block + content[insertAt:]
	}
	return strings.TrimRight(content, "\n") + "\n\n" + block + "\n"
}

// pruneEmptyInferenceSection removes the heading when no inferred block is left
// under it, so reverting the last run leaves the page clean.
func pruneEmptyInferenceSection(content string) string {
	headingAt := strings.Index(content, inferenceBlockHeading)
	if headingAt < 0 {
		return content
	}
	sectionStart := headingAt + len(inferenceBlockHeading)
	sectionEnd := len(content)
	if idx := strings.Index(content[sectionStart:], "\n## "); idx >= 0 {
		sectionEnd = sectionStart + idx
	}
	section := content[sectionStart:sectionEnd]
	if strings.Contains(section, "mcts:inferred") {
		return content
	}
	if strings.TrimSpace(section) != "" {
		return content
	}
	lineStart := strings.LastIndex(content[:headingAt], "\n") + 1
	return strings.TrimRight(content[:lineStart], "\n") + "\n" + content[sectionEnd:]
}

func collapseBlankLines(content string) string {
	for strings.Contains(content, "\n\n\n") {
		content = strings.ReplaceAll(content, "\n\n\n", "\n\n")
	}
	return content
}

// inferenceBlockBody returns the body between runID's markers. ok is false when
// the block is absent or malformed.
func inferenceBlockBody(content, runID string) (string, bool) {
	begin := fmt.Sprintf(inferenceBlockBegin, runID)
	end := fmt.Sprintf(inferenceBlockEnd, runID)
	beginAt := strings.Index(content, begin)
	if beginAt < 0 {
		return "", false
	}
	start := beginAt + len(begin)
	stop := strings.Index(content[start:], end)
	if stop < 0 {
		return "", false
	}
	return strings.Trim(content[start:start+stop], "\n"), true
}

// contentBlockSHA hashes a rendered block body. Hashing the body (not the whole
// page) means unrelated edits elsewhere on the page never raise a conflict.
func contentBlockSHA(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// inferenceSectionSHA hashes every rendered block body on the page, in document
// order. The section, not one run's block, is the unit that the writer owns:
// edges are KB scoped and may be rendered by several runs, so a per-run hash
// could not be stored on the shared edge row.
func inferenceSectionSHA(content string) string {
	matches := inferenceBlockPattern.FindAllStringSubmatch(content, -1)
	if len(matches) == 0 {
		return ""
	}
	bodies := make([]string, 0, len(matches))
	for _, match := range matches {
		bodies = append(bodies, strings.Trim(match[1], "\n"))
	}
	return contentBlockSHA(strings.Join(bodies, "\n"))
}

// inferenceBlockSHAMatch accepts a hash written by the pre-KB-key writer, which
// hashed one run block instead of the whole section. Without it, pages whose
// rows were merged by the migration would look human-edited on the first write.
func inferenceBlockSHAMatch(content, sha string) bool {
	if sha == "" {
		return false
	}
	for _, match := range inferenceBlockPattern.FindAllStringSubmatch(content, -1) {
		if contentBlockSHA(strings.Trim(match[1], "\n")) == sha {
			return true
		}
	}
	return false
}
