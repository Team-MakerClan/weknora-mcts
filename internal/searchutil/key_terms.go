package searchutil

import (
	"sort"
	"strings"
	"unicode"
)

// keyTermStopwords are filtered out before coverage is measured. A natural
// language question carries many function words; counting them would make a
// page fail the coverage gate for reasons unrelated to its subject.
var keyTermStopwords = map[string]struct{}{
	"a": {}, "an": {}, "the": {}, "is": {}, "are": {}, "was": {}, "were": {},
	"be": {}, "been": {}, "being": {}, "am": {}, "of": {}, "to": {}, "in": {},
	"on": {}, "at": {}, "for": {}, "and": {}, "or": {}, "but": {}, "if": {},
	"as": {}, "by": {}, "from": {}, "with": {}, "about": {}, "into": {},
	"than": {}, "then": {}, "there": {}, "their": {}, "this": {}, "that": {},
	"these": {}, "those": {}, "it": {}, "its": {}, "what": {}, "which": {},
	"who": {}, "whom": {}, "whose": {}, "how": {}, "why": {}, "when": {},
	"where": {}, "does": {}, "do": {}, "did": {}, "can": {}, "could": {},
	"should": {}, "would": {}, "will": {}, "shall": {}, "may": {}, "might": {},
	"you": {}, "your": {}, "me": {}, "my": {}, "we": {}, "our": {}, "they": {},
	"them": {}, "he": {}, "she": {}, "his": {}, "her": {}, "i": {}, "not": {},
	"no": {}, "so": {}, "such": {}, "more": {}, "most": {}, "some": {}, "any": {},
	"all": {}, "also": {}, "just": {}, "very": {}, "there's": {},
	"的": {}, "了": {}, "是": {}, "在": {}, "和": {}, "与": {}, "或": {},
	"吗": {}, "呢": {}, "吧": {}, "啊": {}, "什么": {}, "怎么": {}, "如何": {},
	"哪些": {}, "哪个": {}, "为什么": {}, "可以": {}, "是否": {}, "以及": {},
}

// KeyTerms extracts the distinct content terms of a query. The wiki-first
// scheduler compares them against a page's title, slug, aliases and summary to
// decide whether a search hit really covers the question.
//
// It reuses TokenizeSimple for segmentation (jieba for Chinese, whitespace for
// other scripts), then drops punctuation, function words and duplicates. When
// nothing survives, the trimmed query is returned as a single term so callers
// never divide by zero.
func KeyTerms(query string) []string {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	set := TokenizeSimple(query)
	terms := make([]string, 0, len(set))
	seen := make(map[string]struct{}, len(set))
	add := func(term string) {
		term = cleanKeyTerm(term)
		if term == "" {
			return
		}
		if _, stop := keyTermStopwords[term]; stop {
			return
		}
		if _, dup := seen[term]; dup {
			return
		}
		seen[term] = struct{}{}
		terms = append(terms, term)
	}
	for term := range set {
		add(term)
	}
	if len(terms) == 0 {
		add(query)
	}
	if len(terms) == 0 {
		return nil
	}
	sort.Strings(terms)
	return terms
}

// cleanKeyTerm lowercases a token and trims leading/trailing punctuation so
// "rag?" and "RAG" are the same term. Interior punctuation (hyphens, dots) is
// kept: identifiers such as "gpt-4" are meaningful as written.
func cleanKeyTerm(term string) string {
	term = strings.TrimFunc(strings.ToLower(strings.TrimSpace(term)), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	return term
}
