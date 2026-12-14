// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit findings on the X feed branch:
// watermark advances only to successfully converted posts and never
// moves backward; per-portal message identity for breakouts; poll
// catch-up pagination until the previous watermark.

package connector

import (
	"strconv"
	"testing"
	"time"

	"maunium.net/go/mautrix/bridgev2/networkid"

	"go.mau.fi/mautrix-twitter/pkg/feed"
)

func crPost(id string, ts int64) *feed.Post {
	return &feed.Post{ID: id, CreatedAt: testTime(ts)}
}

func testTime(sec int64) time.Time { return time.Unix(sec, 0) }

func crRange(lo, hi int) []*feed.Post {
	out := make([]*feed.Post, 0, hi-lo+1)
	for i := hi; i >= lo; i-- {
		out = append(out, crPost(strconv.Itoa(i), int64(i)))
	}
	return out
}

func TestMergeWatermarkAdvancesOnlyOnSuccess(t *testing.T) {
	posts := []*feed.Post{crPost("100", 100), crPost("200", 200), crPost("300", 300)}
	ok := map[string]bool{"100": true, "200": true, "300": false}
	got := newestSuccessfulID(posts, ok, "")
	if got != "200" {
		t.Fatalf("newestSuccessfulID = %q, want 200 (300 failed conversion)", got)
	}
}

func TestMergeWatermarkNeverRegresses(t *testing.T) {
	posts := []*feed.Post{crPost("100", 100)}
	ok := map[string]bool{"100": true}
	got := newestSuccessfulID(posts, ok, "200")
	if got != "200" {
		t.Fatalf("newestSuccessfulID = %q, want 200 (current watermark wins)", got)
	}
	// Nothing succeeded: watermark unchanged.
	got = newestSuccessfulID(posts, map[string]bool{}, "")
	if got != "" {
		t.Fatalf("newestSuccessfulID with no successes = %q, want empty", got)
	}
}

func TestFeedMessageIDPerPortal(t *testing.T) {
	home := feedMessageID(feedPortalPrefixHome, "2131913661262217381")
	author := feedMessageID(feedPortalPrefixAuthor+"42", "2131913661262217381")
	if home == author {
		t.Fatal("home and breakout message IDs must differ (receiver-scoped dedup)")
	}
	if home != "2131913661262217381" {
		t.Fatalf("home id = %q, want bare tweet id (existing room history)", string(home))
	}
	if feedMessageID(feedPortalPrefixHome, "2131913661262217381") != home {
		t.Fatal("feedMessageID not stable for same portal+post")
	}
	// Thread roots must use the same per-portal identity.
	if feedThreadRootID(feedPortalPrefixAuthor+"42", "999", "") != networkid.MessageID(feedPortalPrefixAuthor+"42/999") {
		t.Fatal("thread root id not portal-scoped")
	}
	// Home keeps the bare tweet id for continuity with already-bridged posts.
	if home != "2131913661262217381" {
		t.Fatalf("home id = %q, want bare tweet id (existing room history)", string(home))
	}
}

func TestCollectPollPagesStopsAtWatermark(t *testing.T) {
	// Page fetcher: page1 (cursor "") -> posts 500..401 bottom B1;
	// page2 (B1) -> posts 400..301 bottom B2. Watermark 350 => both
	// pages collected, stop because page2 contains <= watermark.
	pages := map[string]*feed.Page{
		"":  {Posts: crRange(401, 500), BottomCursor: "B1"},
		"B1": {Posts: crRange(301, 400), BottomCursor: "B2"},
	}
	fetch := func(cursor string) (*feed.Page, error) {
		p, ok := pages[cursor]
		if !ok {
			t.Fatalf("unexpected cursor %q", cursor)
		}
		return p, nil
	}
	res := collectPollPages(fetch, "350", 3)
	if res.Reason != stopCaughtUp {
		t.Fatalf("reason = %v, want caught-up", res.Reason)
	}
	if len(res.Posts) != 200 {
		t.Fatalf("collected %d posts, want 200 (two pages)", len(res.Posts))
	}
	if res.BottomCursor != "B2" {
		t.Fatalf("bottom cursor = %q, want B2", res.BottomCursor)
	}
}

func TestCollectPollPagesStopsWhenCaughtUpFirstPage(t *testing.T) {
	pages := map[string]*feed.Page{
		"": {Posts: crRange(401, 500), BottomCursor: "B1"},
	}
	fetch := func(cursor string) (*feed.Page, error) {
		if cursor != "" {
			t.Fatalf("unexpected catch-up fetch at cursor %q (page already reached watermark)", cursor)
		}
		return pages[cursor], nil
	}
	res := collectPollPages(fetch, "450", 3)
	if res.Reason != stopCaughtUp {
		t.Fatalf("reason = %v, want caught-up (must not request B1)", res.Reason)
	}
	if len(res.Posts) != 100 {
		t.Fatalf("collected %d, want 100 (one page)", len(res.Posts))
	}
	if res.BottomCursor != "B1" {
		t.Fatalf("bottom = %q, want B1", res.BottomCursor)
	}
}
