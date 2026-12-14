// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-6 findings (connector):
// retry origins per post, checkpoint settled-prefix + rebase,
// successful-prefix watermark cap, locked LastError helpers.

package connector

import (
	"testing"

	"go.mau.fi/mautrix-twitter/pkg/feed"
)

func TestRecordRetryOriginPerID(t *testing.T) {
	fm := &FeedPortalMetadata{}
	recordRetryOrigin(fm, "102", "B2")
	recordRetryOrigin(fm, "101", "B1")
	if fm.RetryOrigins["101"] != "B1" || fm.RetryOrigins["102"] != "B2" {
		t.Fatalf("origins = %v, want per-ID B1/B2", fm.RetryOrigins)
	}
	groups := retryGroupsByOrigin(fm)
	if len(groups["B1"]) != 1 || groups["B1"][0] != "101" || len(groups["B2"]) != 1 || groups["B2"][0] != "102" {
		t.Fatalf("groups = %v", groups)
	}
	clearRetry(fm, "101")
	if _, ok := fm.RetryOrigins["101"]; ok {
		t.Fatal("cleared retry must drop its origin")
	}
	if !postIDInRetry(fm, "102") || postIDInRetry(fm, "101") {
		t.Fatal("postIDInRetry mismatch")
	}
}

func TestCheckpointSettledPrefix(t *testing.T) {
	cp := &BreakoutCheckpoint{FromID: "101", ToID: "103", Covered: true}
	cp.addUnsettled("101", "102", "103")
	cp.settle("103")
	if !cp.needsReplay() {
		t.Fatal("unsettled 101/102 must keep replay pending even though 103 settled")
	}
	if cp.DeliveredTo != "" {
		t.Fatalf("DeliveredTo = %q, want empty (no settled prefix yet)", cp.DeliveredTo)
	}
	cp.settle("101")
	if cp.DeliveredTo != "101" {
		t.Fatalf("DeliveredTo = %q, want 101", cp.DeliveredTo)
	}
	cp.settle("102")
	if cp.needsReplay() {
		t.Fatal("all settled + covered must complete")
	}
	if !cp.contains("102") || cp.contains("999") {
		t.Fatal("contains mismatch")
	}
}

func TestCheckpointExtendRebasesOrigin(t *testing.T) {
	cp := &BreakoutCheckpoint{FromID: "101", ToID: "150", Cursor: "B1", Covered: true, DeliveredTo: "150"}
	cp.extend("101", "300", "OPEN", []string{"300"})
	if cp.Cursor != "OPEN" {
		t.Fatalf("Cursor = %q, want rebased OPEN", cp.Cursor)
	}
	if cp.Covered {
		t.Fatal("coverage for old bounds must be invalidated when range extends")
	}
	if cp.DeliveredTo != "" {
		t.Fatalf("DeliveredTo = %q, want reset on extension", cp.DeliveredTo)
	}
	if !cp.needsReplay() {
		t.Fatal("extended checkpoint must need replay")
	}
}

func TestSuccessfulPrefixID(t *testing.T) {
	posts := []*feed.Post{{ID: "100"}, {ID: "101"}, {ID: "102"}}
	if got := successfulPrefixID(posts, map[string]bool{"100": true, "102": true}, "100"); got != "100" {
		t.Fatalf("fail at 101: got %q, want 100 (prefix stops at first failure)", got)
	}
	if got := successfulPrefixID(posts, map[string]bool{"100": true, "101": true, "102": true}, "100"); got != "102" {
		t.Fatalf("all succeed: got %q, want 102", got)
	}
	// Failures at/below the current watermark don't block progress.
	posts2 := []*feed.Post{{ID: "090"}, {ID: "101"}}
	if got := successfulPrefixID(posts2, map[string]bool{"101": true}, "100"); got != "101" {
		t.Fatalf("below-watermark failure ignored: got %q, want 101", got)
	}
}

func TestLastErrorLockHelpers(t *testing.T) {
	fm := &FeedPortalMetadata{LastError: "boom"}
	var lock fakeLock
	if got := lastErrorOf(&lock, fm); got != "boom" {
		t.Fatalf("lastErrorOf = %q", got)
	}
	setLastError(&lock, fm, "bad query")
	if fm.LastError != "bad query" {
		t.Fatalf("setLastError did not write: %q", fm.LastError)
	}
	if !clearLastError(&lock, fm) || fm.LastError != "" {
		t.Fatal("clearLastError failed")
	}
	if clearLastError(&lock, fm) {
		t.Fatal("second clear must report no change")
	}
	if lock.locks == 0 {
		t.Fatal("helpers must take the lock")
	}
}
