package searchutil

import (
	"reflect"
	"testing"
)

func TestKeyTermsFiltersStopwordsAndPunctuation(t *testing.T) {
	got := KeyTerms("What is RAG, and how does it work?")
	// "what", "is", "and", "how", "does", "it" are stopwords.
	want := []string{"rag", "work"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("KeyTerms = %v, want %v", got, want)
	}
}

func TestKeyTermsChinese(t *testing.T) {
	got := KeyTerms("检索增强生成是什么")
	if len(got) == 0 {
		t.Fatal("expected Chinese terms")
	}
	for _, term := range got {
		if term == "是什么" || term == "什么" {
			t.Fatalf("stopword survived: %v", got)
		}
	}
}

func TestKeyTermsFallsBackToWholeQuery(t *testing.T) {
	got := KeyTerms("  ?!  ")
	if len(got) != 0 {
		t.Fatalf("punctuation-only query must yield no terms, got %v", got)
	}
	got = KeyTerms("x")
	if !reflect.DeepEqual(got, []string{"x"}) {
		t.Fatalf("single-rune query = %v", got)
	}
}

func TestKeyTermsDedupes(t *testing.T) {
	got := KeyTerms("RAG rag RAG")
	if !reflect.DeepEqual(got, []string{"rag"}) {
		t.Fatalf("KeyTerms = %v", got)
	}
}
