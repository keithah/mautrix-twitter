// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-2 findings (connector):
// catch-up batch ordering + empty-page cursor following, poll-interval
// bounds, breakout anchor dedup, batch reply resolution.

package connector

import (
	"strconv"
	"testing"

	"maunium.net/go/mautrix/bridgev2/networkid"

	"go.mau.fi/mautrix-twitter/pkg/feed"
)

func cr2Range(lo, hi int) []*feed.Post {
	out := make([]*feed.Post, 0, hi-lo+1)
	for i := hi; i >= lo; i-- {
		out = append(out, &feed.Post{ID: strconv.Itoa(i), CreatedAt: testTime(int64(i))})
	}
	return out
}

func TestCollectPollPagesSortsOldestFirst(t *testing.T) {
	pages := map[string]*feed.Page{
		"":  {Posts: cr2Range(401, 500), BottomCursor: "B1"},
		"B1": {Posts: cr2Range(301, 400), BottomCursor: "B2"},
	}
	fetch := func(cursor string) (*feed.Page, error) { return pages[cursor], nil }
	res := collectPollPages(fetch, "350", 3)
	if res.Reason != stopCaughtUp {
		t.Fatalf("reason = %v, want caught-up", res.Reason)
	}
	if len(res.Posts) != 200 {
		t.Fatalf("collected %d, want 200", len(res.Posts))
	}
	for i := 1; i < len(res.Posts); i++ {
		if compareTweetIDs(res.Posts[i-1].ID, res.Posts[i].ID) >= 0 {
			t.Fatalf("not oldest-first at %d: %s then %s", i, res.Posts[i-1].ID, res.Posts[i].ID)
		}
	}
	if res.Posts[0].ID != "301" || res.Posts[len(res.Posts)-1].ID != "500" {
		t.Fatalf("range %s..%s, want 301..500", res.Posts[0].ID, res.Posts[len(res.Posts)-1].ID)
	}
}

func TestCollectPollPagesFollowsCursorOnEmptyPage(t *testing.T) {
	// Page 2 has no posts (all promoted) but a valid advancing cursor;
	// catch-up must continue to page 3 instead of discarding the cursor.
	pages := map[string]*feed.Page{
		"":   {Posts: cr2Range(451, 500), BottomCursor: "B1"},
		"B1": {Posts: nil, BottomCursor: "B2"},
		"B2": {Posts: cr2Range(401, 450), BottomCursor: "B3"},
	}
	fetch := func(cursor string) (*feed.Page, error) { return pages[cursor], nil }
	res := collectPollPages(fetch, "420", 5)
	if res.Reason != stopCaughtUp {
		t.Fatalf("reason = %v, want caught-up", res.Reason)
	}
	if len(res.Posts) != 100 {
		t.Fatalf("collected %d, want 100 (pages 1+3)", len(res.Posts))
	}
	if res.BottomCursor != "B3" {
		t.Fatalf("bottom = %q, want B3", res.BottomCursor)
	}
}

func TestValidPollIntervalSecs(t *testing.T) {
	for _, bad := range []int{0, -1, -600, 9223372037} {
		if validPollIntervalSecs(bad) {
			t.Fatalf("%d accepted, want rejected", bad)
		}
	}
	for _, good := range []int{1, 120, 3600, 86400} {
		if !validPollIntervalSecs(good) {
			t.Fatalf("%d rejected, want accepted", good)
		}
	}
}

func TestFeedMessageIDsForBatch(t *testing.T) {
	posts := []*feed.Post{
		{ID: "105"},
		{ID: "106", ReplyToID: "105"},
	}
	ids := feedMessageIDsForBatch(feedPortalPrefixAuthor+"42", posts)
	if ids["105"] != networkid.MessageID(feedPortalPrefixAuthor+"42/105") {
		t.Fatalf("parent id = %q", string(ids["105"]))
	}
	// Reply resolution inside a batch must land on the scoped parent ID,
	// even though the parent isn't in the DB yet.
	got := resolveReplyID(feedPortalPrefixAuthor+"42", "105", ids, true)
	if got != ids["105"] {
		t.Fatalf("batch reply id = %q, want scoped %q", string(got), string(ids["105"]))
	}
	// Target not in batch and not stored: home bare ID fallback.
	got = resolveReplyID(feedPortalPrefixAuthor+"42", "999", ids, false)
	if got != networkid.MessageID("999") {
		t.Fatalf("cross-portal reply id = %q, want bare 999", string(got))
	}
}
