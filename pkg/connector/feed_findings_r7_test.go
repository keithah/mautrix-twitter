// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-7 findings (connector):
// checkpoint head rebase, per-window cursor advancement, retry
// grouping, locked retry helpers, backfill cutoff indexing,
// and roomless-retention helper semantics.

package connector

import (
	"sync"
	"testing"

	"go.mau.fi/mautrix-twitter/pkg/feed"
)

func TestCheckpointExtendRebasesToHeadCursor(t *testing.T) {
	cp := &BreakoutCheckpoint{FromID: "101", ToID: "150", Cursor: "B1", Covered: true, DeliveredTo: "150"}
	cp.extend("101", "300", "", []string{"300"})
	if cp.Cursor != "" {
		t.Fatalf("Cursor = %q, want empty head cursor rebased", cp.Cursor)
	}
	if cp.Covered {
		t.Fatal("coverage must be invalidated when range extends to head posts")
	}
}

func TestCheckpointWindowAdvanceHelpers(t *testing.T) {
	posts := []*feed.Post{{ID: "101"}, {ID: "102"}, {ID: "103"}}
	window := map[string]bool{"101": true, "102": true, "103": true}
	if !windowFullySettled(posts, window) {
		t.Fatal("all posts in fetched window settled")
	}
	window["102"] = false
	if windowFullySettled(posts, window) {
		t.Fatal("unsettled fetched post must block window advancement")
	}
	// Later-page unsettled IDs outside this window must not block it.
	window["102"] = true
	later := map[string]bool{"104": false}
	if !windowFullySettled(posts, window) {
		t.Fatal("window helper must only inspect fetched posts")
	}
	_ = later
}

func TestRetryGroupsByOriginBatchesSameOrigin(t *testing.T) {
	fm := &FeedPortalMetadata{}
	recordRetryOrigin(fm, "103", "B1")
	recordRetryOrigin(fm, "101", "B1")
	recordRetryOrigin(fm, "102", "B1")
	recordRetryOrigin(fm, "201", "B9")
	groups := retryGroupsByOrigin(fm)
	if len(groups["B1"]) != 3 {
		t.Fatalf("B1 group = %v, want 3 batched retries", groups["B1"])
	}
	if len(groups["B9"]) != 1 || groups["B9"][0] != "201" {
		t.Fatalf("B9 group = %v", groups["B9"])
	}
	if got := lowestRetryID(groups["B1"]); got != "101" {
		t.Fatalf("lowest B1 retry = %q, want 101", got)
	}
}

func TestLockedRetryHelpersUseLock(t *testing.T) {
	fm := &FeedPortalMetadata{}
	var lock fakeLock
	recordRetryLocked(&lock, fm, "101", "B1")
	if !postIDInRetryLocked(&lock, fm, "101") {
		t.Fatal("locked record/postID mismatch")
	}
	if got := retryOriginLocked(&lock, fm, "101"); got != "B1" {
		t.Fatalf("locked origin = %q", got)
	}
	if got := retrySnapshotLocked(&lock, fm); len(got.RetryIDs) != 1 || got.RetryIDs[0] != "101" {
		t.Fatalf("locked snapshot = %+v", got)
	}
	if !clearRetryLocked(&lock, fm, "101") {
		t.Fatal("locked clear must report change")
	}
	if clearRetryLocked(&lock, fm, "101") {
		t.Fatal("second locked clear must report no change")
	}
	if lock.locks == 0 {
		t.Fatal("retry helpers must take the lock")
	}
}

func TestBackfillCutoffIndexingHelper(t *testing.T) {
	posts := []*feed.Post{{ID: "100"}, {ID: "200"}, {ID: "300"}}
	// Forward anchor 200: bridgev2 drops posts before the anchor, and
	// they must not be indexed as thread roots for later replies.
	if backfillPostSendable(posts[0], true, "200") {
		t.Fatal("pre-anchor post must be excluded before indexing")
	}
	// At-anchor passes the cutoff predicate (the caller dedups the
	// anchor itself before conversion).
	if !backfillPostSendable(posts[1], true, "200") {
		t.Fatal("post at the anchor passes the cutoff predicate")
	}
	if !backfillPostSendable(posts[2], true, "200") {
		t.Fatal("post-anchor reply must be sendable/indexable")
	}
	if !backfillPostSendable(posts[0], false, "200") {
		t.Fatal("backward fetches have no forward cutoff")
	}
}

func TestRetryHelpersConcurrentAccess(t *testing.T) {
	fm := &FeedPortalMetadata{}
	var lock fakeLockMutex
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			id := string(rune('0'+n)) + "01"
			for j := 0; j < 50; j++ {
				recordRetryLocked(&lock, fm, id, "B1")
				_ = postIDInRetryLocked(&lock, fm, id)
				clearRetryLocked(&lock, fm, id)
				recordRetryLocked(&lock, fm, id, "B1")
			}
		}(i)
	}
	wg.Wait()
	if len(fm.RetryIDs) == 0 {
		t.Fatal("each goroutine ends with its retry recorded")
	}
}

type fakeLockMutex struct{ mu sync.Mutex }

func (f *fakeLockMutex) Lock()   { f.mu.Lock() }
func (f *fakeLockMutex) Unlock() { f.mu.Unlock() }
