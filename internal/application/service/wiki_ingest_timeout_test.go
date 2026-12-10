package service

import (
	"testing"
	"time"
)

func TestWikiTaskTimeoutDefaults(t *testing.T) {
	t.Setenv("WEKNORA_WIKI_INGEST_TASK_TIMEOUT", "")
	t.Setenv("WEKNORA_WIKI_FINALIZE_TASK_TIMEOUT", "")
	if got := WikiIngestTaskTimeout(); got != 60*time.Minute {
		t.Fatalf("WikiIngestTaskTimeout() = %v, want 60m", got)
	}
	if got := WikiFinalizeTaskTimeout(); got != 30*time.Minute {
		t.Fatalf("WikiFinalizeTaskTimeout() = %v, want 30m", got)
	}
}

func TestWikiTaskTimeoutEnvOverride(t *testing.T) {
	t.Setenv("WEKNORA_WIKI_INGEST_TASK_TIMEOUT", "3h")
	t.Setenv("WEKNORA_WIKI_FINALIZE_TASK_TIMEOUT", "90m")
	if got := WikiIngestTaskTimeout(); got != 3*time.Hour {
		t.Fatalf("WikiIngestTaskTimeout() = %v, want 3h", got)
	}
	if got := WikiFinalizeTaskTimeout(); got != 90*time.Minute {
		t.Fatalf("WikiFinalizeTaskTimeout() = %v, want 90m", got)
	}
}

func TestWikiTaskTimeoutRejectsInvalid(t *testing.T) {
	t.Setenv("WEKNORA_WIKI_INGEST_TASK_TIMEOUT", "not-a-duration")
	t.Setenv("WEKNORA_WIKI_FINALIZE_TASK_TIMEOUT", "30s") // valid duration but <= 1m
	if got := WikiIngestTaskTimeout(); got != 60*time.Minute {
		t.Fatalf("WikiIngestTaskTimeout() with invalid env = %v, want 60m fallback", got)
	}
	if got := WikiFinalizeTaskTimeout(); got != 30*time.Minute {
		t.Fatalf("WikiFinalizeTaskTimeout() with sub-minute env = %v, want 30m fallback", got)
	}
}
