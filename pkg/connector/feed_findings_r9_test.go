// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-9 findings (connector):
// head recapture rewrites retry origin, collected stop check
// ignores bundled thread items, retry jobs restrict to their
// IDs, continuation writes are locked, error revision clearing.

package connector

import (
	"testing"

	"go.mau.fi/mautrix-twitter/pkg/feed"
)

func TestRecordRetryOriginHeadRecaptureWins(t *testing.T) {
	fm := &FeedPortalMetadata{}
	recordRetryOrigin(fm, "101", "B3")
	// Re-captured on the head page: "" is a real origin (head) and
	// must replace the stale continuation cursor.
	recordRetryOrigin(fm, "101", "")
	if got := retryOriginOf(fm, "101"); got != "" {
		t.Fatalf("origin = %q, want head (empty) after recapture", got)
	}
	if _, ok := fm.RetryOrigins["101"]; !ok {
		t.Fatal("head origin must be recorded explicitly")
	}
}

func TestCollectStopIgnoresBundledThreadItems(t *testing.T) {
	pages := map[string]*feed.Page{
		"": {Posts: []*feed.Post{
			{ID: "90", InThreadModule: true}, // bundled older thread root
			{ID: "295"}, {ID: "300"},
		}, BottomCursor: "B1"},
		"B1": {Posts: []*feed.Post{{ID: "250"}}, BottomCursor: "B2"},
	}
	fetch := func(cursor string) (*feed.Page, error) { return pages[cursor], nil }
	res := collectPollPages(fetch, "100", 3)
	// Root 90 is bundled, not coverage evidence: the collector must
	// continue to page 2 (finding 250) instead of stopping caught-up.
	if res.Reason == stopCaughtUp {
		t.Fatalf("bundled root stopped the scan early: %+v", res.Posts)
	}
	found250 := false
	for _, p := range res.Posts {
		if p.ID == "250" {
			found250 = true
		}
	}
	if !found250 {
		t.Fatal("post 250 on page 2 must be fetched")
	}
	// Ordinary below-watermark post still proves coverage.
	pages2 := map[string]*feed.Page{
		"": {Posts: []*feed.Post{{ID: "90"}, {ID: "300"}}, BottomCursor: "B1"},
	}
	res2 := collectPollPages(func(c string) (*feed.Page, error) { return pages2[c], nil }, "100", 3)
	if res2.Reason != stopCaughtUp {
		t.Fatal("ordinary below-watermark post must stop the scan")
	}
}

func TestRetryJobMembershipHelpers(t *testing.T) {
	if !retryJobContains([]string{"100", "300"}, "300") {
		t.Fatal("300 must be a job member")
	}
	if retryJobContains([]string{"100", "300"}, "150") {
		t.Fatal("150 must not be a job member")
	}
	if !retryJobContains(nil, "150") {
		t.Fatal("nil job IDs (checkpoint job) must not restrict")
	}
}

func TestRecordRetryContinuationLocked(t *testing.T) {
	fm := &FeedPortalMetadata{}
	var lock fakeLock
	recordRetryLocked(&lock, fm, "101", "")
	recordRetryContinuationLocked(&lock, fm, "101", "B3")
	if got := retryOriginOf(fm, "101"); got != "B3" {
		t.Fatalf("origin = %q, want B3", got)
	}
	if lock.locks == 0 {
		t.Fatal("continuation write must take the lock")
	}
}

func TestErrorRevisionClearing(t *testing.T) {
	fm := &FeedPortalMetadata{}
	var lock fakeLock
	setLastError(&lock, fm, "timeout") // rev 1
	revAtStart := errorRevisionLocked(&lock, fm)
	// Newer failure with identical text bumps the revision.
	setLastError(&lock, fm, "timeout") // rev 2
	if clearLastErrorIfRevision(&lock, fm, revAtStart) {
		t.Fatal("stale revision must not clear a newer error")
	}
	if got := lastErrorOf(&lock, fm); got != "timeout" {
		t.Fatalf("error lost: %q", got)
	}
	// Current revision clears.
	revNow := errorRevisionLocked(&lock, fm)
	if !clearLastErrorIfRevision(&lock, fm, revNow) {
		t.Fatal("current revision must clear")
	}
	if fm.LastError != "" {
		t.Fatalf("error not cleared: %q", fm.LastError)
	}
	// Every new failure bumps: empty->error transitions too.
	setLastError(&lock, fm, "boom")
	if rev := errorRevisionLocked(&lock, fm); rev <= revNow {
		t.Fatalf("revision did not bump: %d <= %d", rev, revNow)
	}
}
