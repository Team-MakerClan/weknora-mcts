package types

import (
	"testing"
	"time"
)

func TestOutboxDedupeKeyBucketsByWindow(t *testing.T) {
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	bucket := 10 * time.Minute

	same := OutboxDedupeKey("kb-1", InferenceReasonMigrate, now.Add(2*time.Minute), bucket)
	base := OutboxDedupeKey("kb-1", InferenceReasonMigrate, now, bucket)
	if base != same {
		t.Fatal("same bucket must produce the same dedupe key")
	}

	if next := OutboxDedupeKey("kb-1", InferenceReasonMigrate, now.Add(11*time.Minute), bucket); next == base {
		t.Fatal("a later bucket must produce a new dedupe key")
	}
	if otherReason := OutboxDedupeKey("kb-1", InferenceReasonMigrateSource, now, bucket); otherReason == base {
		t.Fatal("different reasons must not collide")
	}
	if otherKB := OutboxDedupeKey("kb-2", InferenceReasonMigrate, now, bucket); otherKB == base {
		t.Fatal("different KBs must not collide")
	}
}
