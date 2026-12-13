// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-3 findings (connector):
// collector stop reasons, resumed-gap delivery watermark, timestamp
// tie-break, thread-root resolvability.

package connector

import (
	"strconv"
	"testing"

	"go.mau.fi/mautrix-twitter/pkg/feed"
)

func cr3Range(lo, hi int, sameTS bool) []*feed.Post {
	out := make([]*feed.Post, 0, hi-lo+1)
	for i := hi; i >= lo; i-- {
		ts := int64(i)
		if sameTS {
			ts = 1000
		}
		out = append(out, &feed.Post{ID: strconv.Itoa(i), CreatedAt: testTime(ts)})
	}
	return out
}

// A capped collector that still has a next page must report
// "more work" so the caller keeps the resume cursor instead of
// clearing pending state.
func TestCollectPollPagesReportsCapWithMore(t *testing.T) {
	pages := map[string]*feed.Page{
		"":   {Posts: cr3Range(451, 500, false), BottomCursor: "B1"},
		"B1": {Posts: cr3Range(401, 450, false), BottomCursor: "B2"},
		"B2": {Posts: cr3Range(351, 400, false), BottomCursor: "B3"},
	}
	fetch := func(cursor string) (*feed.Page, error) { return pages[cursor], nil }
	res := collectPollPages(fetch, "300", 3)
	if res.Reason != stopCapMore {
		t.Fatalf("reason = %v, want cap-more (B3 remains)", res.Reason)
	}
	if res.BottomCursor != "B3" {
		t.Fatalf("bottom = %q, want B3", res.BottomCursor)
	}
}

// Exhaustion (final page above the stop watermark, no next cursor)
// must report exhausted so pending state clears and head polling resumes.
func TestCollectPollPagesReportsExhausted(t *testing.T) {
	pages := map[string]*feed.Page{
		"C1": {Posts: cr3Range(151, 200, false), BottomCursor: ""},
	}
	fetch := func(cursor string) (*feed.Page, error) { return pages[cursor], nil }
	res := collectPollPagesFrom(fetch, "C1", "100", 3)
	if res.Reason != stopExhausted {
		t.Fatalf("reason = %v, want exhausted", res.Reason)
	}
}

// Equal created_at seconds: ascending tweet ID breaks the tie so the
// stable sort can't strand the lower ID behind the watermark.
func TestCollectPollPagesTieBreaksByID(t *testing.T) {
	pages := map[string]*feed.Page{
		"": {Posts: cr3Range(101, 102, true), BottomCursor: "B1"},
	}
	fetch := func(cursor string) (*feed.Page, error) {
		if cursor != "" {
			// Second page reaches the watermark so collection stops;
			// what matters here is the ordering of page 1's posts.
			return &feed.Page{Posts: cr3Range(99, 100, true), BottomCursor: ""}, nil
		}
		return pages[cursor], nil
	}
	resAll := collectPollPages(fetch, "100", 3)
	var got []*feed.Post
	for _, p := range resAll.Posts {
		if p.ID == "101" || p.ID == "102" {
			got = append(got, p)
		}
	}
	if len(got) != 2 || got[0].ID != "101" || got[1].ID != "102" {
		t.Fatalf("order = %v, want 101,102", func() []string {
			ids := make([]string, len(got))
			for i, p := range got {
				ids[i] = p.ID
			}
			return ids
		}())
	}
}

// Empty capped scan (all pages filtered, cursors advancing) must NOT
// report caught-up: reason stays cap-more with the last cursor kept.
func TestCollectPollPagesEmptyCappedKeepsCursor(t *testing.T) {
	pages := map[string]*feed.Page{
		"":   {Posts: nil, BottomCursor: "B1"},
		"B1": {Posts: nil, BottomCursor: "B2"},
		"B2": {Posts: nil, BottomCursor: "B3"},
	}
	fetch := func(cursor string) (*feed.Page, error) { return pages[cursor], nil }
	res := collectPollPages(fetch, "100", 3)
	if len(res.Posts) != 0 {
		t.Fatalf("posts = %d, want 0", len(res.Posts))
	}
	if res.BottomCursor != "B3" || res.Reason != stopCapMore {
		t.Fatalf("bottom=%q reason=%v, want B3/cap-more", res.BottomCursor, res.Reason)
	}
}

// Thread root is set only when the root resolves locally (stored or
// in this batch) — never for a breakout-scoped root that won't exist.
func TestThreadRootResolvable(t *testing.T) {
	if threadRootResolvable(feedPortalPrefixHome, "105", nil, false) {
		t.Fatal("home root with no local copy must not resolve (bare ID alone does not prove presence)")
	}
	if !threadRootResolvable(feedPortalPrefixHome, "105", map[string]bool{"105": true}, false) {
		t.Fatal("home root in batch should resolve")
	}
	if threadRootResolvable(feedPortalPrefixAuthor+"42", "105", nil, false) {
		t.Fatal("breakout root with no local copy must not resolve")
	}
	batch := map[string]bool{"105": true}
	if !threadRootResolvable(feedPortalPrefixAuthor+"42", "105", batch, false) {
		t.Fatal("in-batch root should resolve")
	}
	if !threadRootResolvable(feedPortalPrefixAuthor+"42", "105", nil, true) {
		t.Fatal("stored root should resolve")
	}
}
