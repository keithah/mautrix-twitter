// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-11 findings (connector):
// retry generation guard, timestamp cutoff sendability,
// in-range window posts, terminal-scan retry retirement,
// whole-value poll interval parsing.

package connector

import (
	"testing"
	"time"

	"go.mau.fi/mautrix-twitter/pkg/feed"
)

func TestRetryContinuationSameOriginRecaptureGuard(t *testing.T) {
	fm := &FeedPortalMetadata{}
	recordRetryOrigin(fm, "120", "B1")
	gen := retryGenerationOf(fm, "120")
	// Fresh capture from the SAME cursor bumps the generation.
	recordRetryOrigin(fm, "120", "B1")
	if retryGenerationOf(fm, "120") == gen {
		t.Fatal("same-origin recapture must bump retry generation")
	}
	gen2 := retryGenerationOf(fm, "120")
	// Stale continuation started at gen must not overwrite.
	recordRetryContinuationGuarded(fm, "120", gen, "B1", "B3")
	if got := retryOriginOf(fm, "120"); got != "B1" {
		t.Fatalf("origin = %q, want B1 preserved", got)
	}
	// Current-generation continuation advances.
	recordRetryContinuationGuarded(fm, "120", gen2, "B1", "B3")
	if got := retryOriginOf(fm, "120"); got != "B3" {
		t.Fatalf("origin = %q, want B3", got)
	}
}

func TestBackfillSendableUsesTimestampCutoff(t *testing.T) {
	anchorTS := time.Unix(125, 0)
	sameSecond := &feed.Post{ID: "101", CreatedAt: time.Unix(125, 0)}
	before := &feed.Post{ID: "110", CreatedAt: time.Unix(124, 0)}
	after := &feed.Post{ID: "103", CreatedAt: time.Unix(126, 0)}
	var zero time.Time
	if !backfillPostSendableTS(sameSecond, true, zero) {
		t.Fatal("same-second root is kept by the sender")
	}
	if backfillPostSendableTS(before, true, anchorTS) {
		t.Fatal("strictly-before-anchor post is dropped by the sender")
	}
	if !backfillPostSendableTS(after, true, anchorTS) {
		t.Fatal("after-anchor post is kept")
	}
	if !backfillPostSendableTS(before, false, anchorTS) {
		t.Fatal("backward fetches have no cutoff")
	}
	if !backfillPostSendableTS(before, true, zero) {
		t.Fatal("no anchor timestamp means no cutoff")
	}
}

func TestInRangeMatchingPostsFilter(t *testing.T) {
	cp := &BreakoutCheckpoint{FromID: "100", ToID: "120"}
	posts := []*feed.Post{
		{ID: "090", AuthorID: "42"}, // author match, below range
		{ID: "110", AuthorID: "42"}, // author match, in range
		{ID: "150", AuthorID: "42"}, // author match, above range
		{ID: "115", AuthorID: "7"},  // in range, other author
		{ID: "116", AuthorID: "42"}, // in range, author match
	}
	got := inRangeMatchingPosts(posts, cp, "42")
	if len(got) != 2 || got[0].ID != "110" || got[1].ID != "116" {
		t.Fatalf("in-range matching = %v, want [110 116]", postIDs(got))
	}
}

func TestRetireUnreachableRetriesOnTerminalScan(t *testing.T) {
	fm := &FeedPortalMetadata{}
	recordRetryOrigin(fm, "101", "B1")
	recordRetryOrigin(fm, "102", "B1")
	found := map[string]bool{"102": true}
	// Terminal (exhausted) scan from the valid origin: absent 101
	// retires; found 102 keeps its record (delivery outcome owns it).
	retireUnreachedRetries(fm, found, "B1", stopExhausted)
	if postIDInRetry(fm, "101") {
		t.Fatal("deleted/unreachable 101 must retire on terminal scan")
	}
	if !postIDInRetry(fm, "102") {
		t.Fatal("found 102 must keep its retry record")
	}
	// Cap/repeated/error scans never retire.
	recordRetryOrigin(fm, "103", "B1")
	retireUnreachedRetries(fm, found, "B1", stopCapMore)
	if !postIDInRetry(fm, "103") {
		t.Fatal("capped scan must not retire")
	}
	retireUnreachedRetries(fm, found, "B1", stopRepeatedCursor)
	if !postIDInRetry(fm, "103") {
		t.Fatal("repeated-cursor scan must not retire")
	}
	// Origin moved meanwhile: stale scan must not retire.
	recordRetryOrigin(fm, "104", "B9")
	retireUnreachedRetries(fm, found, "B1", stopExhausted)
	if !postIDInRetry(fm, "104") {
		t.Fatal("stale-origin scan must not retire a moved retry")
	}
}

func TestParsePollIntervalWholeValue(t *testing.T) {
	if secs, ok := parsePollIntervalValue("30"); !ok || secs != 30 {
		t.Fatalf("30 -> %d,%v", secs, ok)
	}
	for _, bad := range []string{"1.5", "30x", "abc", "", "-5", "999999999999999999999"} {
		if _, ok := parsePollIntervalValue(bad); ok {
			t.Fatalf("%q must be rejected", bad)
		}
	}
	if _, ok := parsePollIntervalValue(" 45 "); !ok {
		t.Fatal("trimmed 45 must parse")
	}
}
