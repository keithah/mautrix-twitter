// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-10 findings (connector):
// repeated-cursor stop reason, active catch-up marker, forward
// coverage excluding bundled items, conditional retry
// continuation, locked portal save helper.

package connector

import (
	"testing"

	"go.mau.fi/mautrix-twitter/pkg/feed"
)

func TestCollectRepeatedCursorNotExhausted(t *testing.T) {
	pages := map[string]*feed.Page{
		"B1": {Posts: []*feed.Post{{ID: "300"}}, BottomCursor: "B1"},
	}
	res := collectPollPagesFrom(func(c string) (*feed.Page, error) { return pages[c], nil }, "B1", "100", 3)
	// Repeated cursor before reaching the stop watermark is NOT
	// exhaustion: the gap may be uncovered, so the caller must
	// retain the resume point instead of clearing pending state.
	if res.Reason == stopExhausted {
		t.Fatal("repeated cursor must not mark the scan exhausted")
	}
	if res.Reason != stopRepeatedCursor {
		t.Fatalf("reason = %v, want stopRepeatedCursor", res.Reason)
	}
	if pollStopCompleted(res.Reason) {
		t.Fatal("repeated-cursor scan must not complete")
	}
	// Genuinely terminal page (no next cursor) still completes.
	pages2 := map[string]*feed.Page{
		"B1": {Posts: []*feed.Post{{ID: "300"}}, BottomCursor: ""},
	}
	res2 := collectPollPagesFrom(func(c string) (*feed.Page, error) { return pages2[c], nil }, "B1", "100", 3)
	if res2.Reason != stopExhausted {
		t.Fatalf("terminal page reason = %v, want stopExhausted", res2.Reason)
	}
}

func TestCatchupResumeCondition(t *testing.T) {
	// Active marker with empty fields still means resume.
	if !catchupPending("", "", true) {
		t.Fatal("active marker must count as pending")
	}
	if catchupPending("", "", false) {
		t.Fatal("no marker/fields must not be pending (head scan)")
	}
	if !catchupPending("B1", "", false) || !catchupPending("", "100", false) {
		t.Fatal("legacy pending fields must still resume")
	}
}

func TestForwardCoverageIgnoresBundledItems(t *testing.T) {
	posts := []*feed.Post{
		{ID: "90", InThreadModule: true},
		{ID: "251"}, {ID: "300"},
	}
	if pageCoversWatermark(posts, "100") {
		t.Fatal("bundled root 90 must not prove coverage of watermark 100")
	}
	posts2 := []*feed.Post{{ID: "90"}, {ID: "251"}}
	if !pageCoversWatermark(posts2, "100") {
		t.Fatal("ordinary post at/below watermark must prove coverage")
	}
	if pageCoversWatermark(posts, "") {
		t.Fatal("empty watermark: coverage helper is only called with one")
	}
}

func TestRetryContinuationConditionalOnOrigin(t *testing.T) {
	// Superseded by the generation-guarded continuation
	// (TestRetryContinuationSameOriginRecaptureGuard): captures bump
	// the generation, so a stale scan's continuation is a no-op.
	fm := &FeedPortalMetadata{}
	recordRetryOrigin(fm, "120", "B1")
	gen := retryGenerationOf(fm, "120")
	// Backfill recaptures on a newer page meanwhile.
	recordRetryOrigin(fm, "120", "B9")
	// Stale scan continuation (started from B1) must not overwrite.
	recordRetryContinuationGuarded(fm, "120", gen, "B1", "B3")
	if got := retryOriginOf(fm, "120"); got != "B9" {
		t.Fatalf("origin = %q, want B9 preserved", got)
	}
	// Matching generation advances normally.
	gen2 := retryGenerationOf(fm, "120")
	recordRetryContinuationGuarded(fm, "120", gen2, "B9", "B3")
	if got := retryOriginOf(fm, "120"); got != "B3" {
		t.Fatalf("origin = %q, want B3 after matching continuation", got)
	}
}

func TestLockedSaveHelperTakesLock(t *testing.T) {
	var lock fakeLock
	// Save is exercised against the lock contract only (no portal
	// in unit scope): the helper must lock around its callback.
	called := false
	withFeedVarsLock(&lock, func() { called = true })
	if !called {
		t.Fatal("helper must run its callback")
	}
	if lock.locks == 0 {
		t.Fatal("helper must take the lock")
	}
}
