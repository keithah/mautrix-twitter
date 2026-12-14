// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-8 findings (connector):
// retry continuations move origins forward, checkpoint results
// bind to the range/origin that produced them, conversion
// failures never mutate the active catch-up stop, poller stop
// tracks generations, and forward backfill counts only sent
// posts as covered.

package connector

import (
	"testing"

	"go.mau.fi/mautrix-twitter/pkg/feed"
)

func TestRetryContinuationAdvancesOrigin(t *testing.T) {
	fm := &FeedPortalMetadata{}
	recordRetryOrigin(fm, "101", "")
	// Capped retry scan from the head reached B3 without its target;
	// the retry origin must continue from B3, not restart at head.
	recordRetryContinuation(fm, "101", "B3")
	if got := retryOriginOf(fm, "101"); got != "B3" {
		t.Fatalf("origin = %q, want B3 continuation", got)
	}
	// A later capture of the same post on a fresher page rewrites
	// the origin to that page's cursor (moving head).
	recordRetryOrigin(fm, "101", "B9")
	if got := retryOriginOf(fm, "101"); got != "B9" {
		t.Fatalf("origin = %q, want rewritten B9", got)
	}
	// Continuation to an empty bottom (exhausted) clears the retry:
	// the target is beyond the scan and no cursor can reach it now.
	recordRetryContinuation(fm, "101", "")
	if postIDInRetry(fm, "101") {
		t.Fatal("exhausted continuation must clear unreachable retry")
	}
}

func TestCheckpointResultBindsToRange(t *testing.T) {
	cp := &BreakoutCheckpoint{FromID: "100", ToID: "120", Cursor: "B1"}
	if !cp.matchesRange("100", "120", "B1") {
		t.Fatal("same range/origin must match")
	}
	// Range extended newer-ward after the scan started (lookup
	// failed again): the old result must not advance the new range.
	cp.extend("100", "350", "", []string{"301"})
	if cp.matchesRange("100", "120", "B1") {
		t.Fatal("extended range must not match the old scan result")
	}
	if !cp.matchesRange("100", "350", "") {
		t.Fatal("new range/head origin must match its own result")
	}
}

func TestRecordFailureKeepsCatchupStop(t *testing.T) {
	fm := &FeedPortalMetadata{PendingCursor: "Bbelow401", PendingStopBefore: ""}
	fm2 := &FeedPortalMetadata{PendingCursor: "Bx", PendingStopBefore: "100"}
	recordRetryLocked(&fakeLock{}, fm, "525", "Bhead")
	if fm.PendingStopBefore != "" || fm.PendingCursor != "Bbelow401" {
		t.Fatalf("empty stop mutated: stop=%q cursor=%q", fm.PendingStopBefore, fm.PendingCursor)
	}
	recordRetryLocked(&fakeLock{}, fm2, "525", "Bhead")
	if fm2.PendingStopBefore != "100" || fm2.PendingCursor != "Bx" {
		t.Fatalf("existing stop mutated: stop=%q cursor=%q", fm2.PendingStopBefore, fm2.PendingCursor)
	}
	if !postIDInRetry(fm, "525") || retryOriginOf(fm, "525") != "Bhead" {
		t.Fatal("retry id/origin must still be recorded")
	}
}

func TestPollerStopGenerationTracking(t *testing.T) {
	genA := make(chan struct{})
	genB := make(chan struct{})
	close(genA)
	close(genB) // both already exited; stop must still terminate
	// Installed genB differs from tracked genA: stop waits on genB.
	if got := nextStopGeneration(genA, genB); got != genB {
		t.Fatal("replacement generation must become the tracked one")
	}
	// Once genB is tracked and still installed, no next generation.
	if done := nextStopGeneration(genB, genB); done != nil {
		t.Fatalf("stopped generation must clear handles, next=%v", done)
	}
	other := make(chan struct{})
	if got := nextStopGeneration(genA, other); got != other {
		t.Fatal("replacement generation must become the tracked one")
	}
	if got := nextStopGeneration(genA, nil); got != nil {
		t.Fatal("no installed generation must clear handles")
	}
}

func TestForwardBackfillCoveredPrefixExcludesCutoff(t *testing.T) {
	posts := []*feed.Post{{ID: "100"}, {ID: "110"}, {ID: "130"}}
	succeeded := map[string]bool{"100": true, "110": true, "130": true}
	// Anchor 120: 110 is dropped by the forward sender, so the
	// covered prefix must stop at 100 even though all converted.
	if got := coveredPrefixID(posts, succeeded, true, "120", ""); got != "" {
		t.Fatalf("covered prefix = %q, want empty-stop (100 not > watermark)", got)
	}
	// Anchor 120, watermark 100 (the finding's scenario): 110 is
	// dropped by the forward sender, so the covered prefix must
	// stop at the watermark -- converting 110 must not let the
	// commit jump to 130 over an unsent post.
	if got := coveredPrefixID(posts, succeeded, true, "120", "100"); got != "100" {
		t.Fatalf("covered prefix = %q, want 100 (110 dropped by cutoff)", got)
	}
	// With watermark below the first post, both 100 and 110 are
	// pre-anchor drops: nothing above the watermark is covered.
	if got := coveredPrefixID(posts, succeeded, true, "120", "90"); got != "90" {
		t.Fatalf("covered prefix = %q, want 90 (pre-anchor posts never covered)", got)
	}
	// No anchor: ordinary successful prefix.
	if got := coveredPrefixID(posts, succeeded, true, "", "90"); got != "130" {
		t.Fatalf("covered prefix = %q, want 130", got)
	}
	// Backward: cutoff does not apply.
	if got := coveredPrefixID(posts, succeeded, false, "120", "90"); got != "130" {
		t.Fatalf("backward covered prefix = %q, want 130", got)
	}
}
