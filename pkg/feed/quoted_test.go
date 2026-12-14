// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can locally ini

// Tests for the inline quoted-post rendering: the parser retains
// the quoted post, ToMessageData carries its media, and the
// connector renders the quote block (author + text) inline.

package feed

import (
	"testing"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

func quotedTweetMap() map[string]any {
	return map[string]any{
		"__typename": "Tweet", "rest_id": "900",
		"core": map[string]any{"user_results": map[string]any{"result": map[string]any{
			"__typename": "User", "rest_id": "55",
			"legacy": map[string]any{"id_str": "55", "screen_name": "carol", "name": "Carol Quoted"},
		}}},
		"legacy": map[string]any{
			"id_str": "900", "full_text": "the quoted original text", "created_at": "Wed Dec 10 11:00:00 +0000 2026",
			"user_id_str": "55",
			"entities": map[string]any{
				"user_mentions": []any{}, "urls": []any{},
				"media": []any{map[string]any{
					"id": 9, "id_str": "qm1", "url": "https://t.co/qm1", "type": "photo",
					"media_url_https": "https://pbs.twimg.com/media/qm1.jpg",
					"indices":         []any{0, 5},
				}},
			},
		},
	}
}

func quotingTweetMap() map[string]any {
	return map[string]any{
		"__typename": "Tweet", "rest_id": "901",
		"core": map[string]any{"user_results": map[string]any{"result": map[string]any{
			"__typename": "User", "rest_id": "42",
			"legacy": map[string]any{"id_str": "42", "screen_name": "alice", "name": "Alice"},
		}}},
		"quoted_status_result": map[string]any{"result": quotedTweetMap()},
		"legacy": map[string]any{
			"id_str": "901", "full_text": "my take on this", "created_at": "Wed Dec 10 12:00:00 +0000 2026",
			"user_id_str": "42",
			"entities":    map[string]any{"user_mentions": []any{}, "urls": []any{}},
		},
	}
}

func TestParseRetainsQuotedPost(t *testing.T) {
	page, err := ParseTimelinePage(mustJSON(t, quotingTweetMap()))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 1 {
		t.Fatalf("posts = %d, want 1", len(page.Posts))
	}
	p := page.Posts[0]
	if p.Text != "my take on this" {
		t.Fatalf("text = %q", p.Text)
	}
	q := p.QuotedPost()
	if q == nil {
		t.Fatal("quoted post must be retained")
	}
	if q.ID != "900" || q.Text != "the quoted original text" || q.AuthorID != "55" {
		t.Fatalf("quoted = id %q text %q author %q", q.ID, q.Text, q.AuthorID)
	}
	if len(q.Media) != 1 {
		t.Fatalf("quoted media = %d, want 1", len(q.Media))
	}
	// AuthorUsers includes the quoted author (ghost resolution).
	users := AuthorUsers(page.Posts)
	carol, ok := users["55"]
	if !ok || carol.ScreenName != "carol" {
		t.Fatalf("quoted author missing from AuthorUsers: %v", users)
	}
	// ToMessageData carries quoted media as attachments.
	msg := p.ToMessageData()
	if len(msg.Attachments) != 1 || msg.Attachments[0].Photo == nil {
		t.Fatalf("attachments = %+v, want 1 photo", msg.Attachments)
	}
}

func TestAuthorIDsNeedingResolution(t *testing.T) {
	withHandle := &Post{ID: "1", AuthorID: "42",
		Author: &types.User{IDStr: "42", ScreenName: "alice", Name: "Alice"}}
	noHandle := &Post{ID: "2", AuthorID: "1876218211"} // embedded record absent
	shareOfNoHandle := &Post{ID: "3", AuthorID: "77", IsRepost: true,
		Author:   &types.User{IDStr: "77", ScreenName: "bob", Name: "Bob"},
		RepostOf: &Post{ID: "4", AuthorID: "2414834689"}} // reposter HAS handle, original doesn't
	quoteNoHandle := &Post{ID: "5", AuthorID: "42",
		Author: &types.User{IDStr: "42", ScreenName: "alice", Name: "Alice"},
		Quoted: &Post{ID: "6", AuthorID: "999"}}
	got := AuthorIDsNeedingResolution([]*Post{withHandle, noHandle, shareOfNoHandle, quoteNoHandle, noHandle})
	want := map[string]bool{"1876218211": true, "2414834689": true, "999": true}
	if len(got) != len(want) {
		t.Fatalf("got %v, want keys %v", got, want)
	}
	for _, id := range got {
		if !want[id] {
			t.Fatalf("unexpected id %q in %v", id, got)
		}
	}
}

// TestAuthorIDsNeedingResolutionHandleOnly pins RevEngine round-4
// #15: handle-only records (screen name, no display name) still
// need warming so the cache merge can supply the name.
func TestAuthorIDsNeedingResolutionHandleOnly(t *testing.T) {
	p := &Post{ID: "1", AuthorID: "42",
		Author: &types.User{IDStr: "42", ScreenName: "alice"}}
	got := AuthorIDsNeedingResolution([]*Post{p})
	if len(got) != 1 || got[0] != "42" {
		t.Fatalf("handle-only author must need resolution, got %v", got)
	}
	full := &Post{ID: "2", AuthorID: "43",
		Author: &types.User{IDStr: "43", ScreenName: "bob", Name: "Bob"}}
	if got := AuthorIDsNeedingResolution([]*Post{full}); len(got) != 0 {
		t.Fatalf("full record must not need resolution, got %v", got)
	}
}
