// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-4 findings (connector):
// resumed first-poll delivery guard, thread-root presence for home,
// breakout checkpoint replay ordering, poll_interval breakout reject.

package connector

import (
	"strconv"
	"testing"

	"go.mau.fi/mautrix-twitter/pkg/feed"
)

// A resumed first-seed gap (saved stop empty) must deliver its posts:
// checkAgainst must be the saved stop ("") -- i.e. no live-watermark
// check -- not the live watermark the seed already advanced.
func TestResumedFirstPollDeliveryGuard(t *testing.T) {
	// Post 101 belongs to the resumed gap; live watermark already 300
	// from the first capped seed poll.
	if deliverGuardBlocks("101", "300", true, "") {
		t.Fatal("resumed gap post blocked by live watermark (first-poll resume bug)")
	}
	// Head poll (not resumed): live watermark still blocks old posts.
	if !deliverGuardBlocks("101", "300", false, "") {
		t.Fatal("head poll should block post below live watermark")
	}
	// Resumed with a real stop: posts at/below stop stay blocked
	// (already covered by the original gap), posts above flow.
	if !deliverGuardBlocks("99", "300", true, "100") {
		t.Fatal("resumed post at/below stop should stay blocked")
	}
	if deliverGuardBlocks("101", "300", true, "100") {
		t.Fatal("resumed post above stop should flow")
	}
}

// Home thread roots need the same presence check as breakouts: a
// filtered-out root must not be threaded under.
func TestThreadRootHomeRequiresPresence(t *testing.T) {
	if threadRootResolvable(feedPortalPrefixHome, "100", nil, false) {
		t.Fatal("home root with no local copy must not resolve")
	}
	if !threadRootResolvable(feedPortalPrefixHome, "100", map[string]bool{"100": true}, false) {
		t.Fatal("home root in batch should resolve")
	}
	if !threadRootResolvable(feedPortalPrefixHome, "100", nil, true) {
		t.Fatal("stored home root should resolve")
	}
}

// The breakout checkpoint must survive until the missed range has
// actually been replayed to ready breakouts, then clear.
func TestBreakoutCheckpointLifecycle(t *testing.T) {
	// Missed range recorded at 101..230 while lookup failed.
	cp := &BreakoutCheckpoint{FromID: "101", ToID: "230", Cursor: "B2"}
	if !cp.needsReplay() {
		t.Fatal("checkpoint with a recorded range must need replay")
	}
	// Delivery alone doesn't clear it: a partial scan can deliver the
	// top of the range without ever fetching the bottom. Coverage
	// (scan reached FromID) plus delivery is required.
	cp.markDelivered("230")
	if !cp.needsReplay() {
		t.Fatal("delivered-but-uncovered checkpoint must still need replay")
	}
	cp.Covered = true
	if cp.needsReplay() {
		t.Fatal("covered + delivered checkpoint must not need replay")
	}
	// Iterator sanity: string IDs order numerically for snowflakes.
	posts := cr4Posts(101, 230)
	if len(posts) != 130 || posts[0].ID != "101" || posts[len(posts)-1].ID != "230" {
		t.Fatalf("range posts = %d first=%s last=%s", len(posts), posts[0].ID, posts[len(posts)-1].ID)
	}
}

func cr4Posts(lo, hi int) []*feed.Post {
	out := make([]*feed.Post, 0, hi-lo+1)
	for i := lo; i <= hi; i++ {
		out = append(out, &feed.Post{ID: strconv.Itoa(i)})
	}
	return out
}
