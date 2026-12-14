// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-2 findings (feed package):
// repost filter semantics (blocked original author, keyword check on
// displayed text), note entity_set media fallback, promotedMetadata.

package feed

import (
	"testing"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

func cr2Post(id, authorID, screen, text string) *Post {
	p := &Post{ID: id, AuthorID: authorID, Text: text}
	if screen != "" {
		p.Author = &types.User{IDStr: authorID, ScreenName: screen}
	}
	return p
}

// Blocked original author: Bob reposts Alice; blocking Alice must drop it.
func TestFilterBlocksRepostOfBlockedAuthor(t *testing.T) {
	orig := cr2Post("200", "42", "alice", "hello world")
	share := cr2Post("300", "77", "bob", "RT @alice: hello world")
	share.IsRepost = true
	share.RepostOf = orig
	v := &Variables{BlockedUsers: []string{"42"}}
	got := v.Filter([]*Post{share})
	if len(got) != 0 {
		t.Fatalf("repost of blocked author kept: %+v", got)
	}
	// Blocking the reposter still works too.
	v2 := &Variables{BlockedUsers: []string{"@bob"}}
	if got := v2.Filter([]*Post{share}); len(got) != 0 {
		t.Fatalf("repost by blocked user kept: %+v", got)
	}
	// Direct post by blocked author still dropped (unchanged behavior).
	if got := v.Filter([]*Post{orig}); len(got) != 0 {
		t.Fatalf("direct blocked post kept: %+v", got)
	}
}

// Keywords must match the displayed (original) text of a repost, not just
// the outer RT preview text.
func TestFilterKeywordMatchesRepostOriginalText(t *testing.T) {
	orig := cr2Post("200", "42", "alice", "big product launch today (also zebrafishword beyond any preview truncation)")
	share := cr2Post("300", "77", "bob", "RT @alice: big product launch\u2026")
	share.IsRepost = true
	share.RepostOf = orig
	// zebrafishword appears ONLY in the original's full text (beyond
	// the outer preview): this assertion fails unless Filter checks
	// the displayed original text.
	v := &Variables{BlockedKeywords: []string{"zebrafishword"}}
	if got := v.Filter([]*Post{share}); len(got) != 0 {
		t.Fatalf("repost with keyword only in original kept: %+v", got)
	}
	v = &Variables{BlockedKeywords: []string{"launch"}}
	if got := v.Filter([]*Post{share}); len(got) != 0 {
		t.Fatalf("repost with keyword in preview kept: %+v", got)
	}
	// Outer-text-only match still drops (existing behavior preserved).
	outerOnly := cr2Post("301", "77", "bob", "launch party")
	outerOnly.IsRepost = true
	outerOnly.RepostOf = cr2Post("201", "42", "alice", "totally fine")
	if got := v.Filter([]*Post{outerOnly}); len(got) != 0 {
		t.Fatalf("repost with keyword in outer text kept: %+v", got)
	}
}

// Note entity_set without media must not discard legacy entities media.
func TestParseNoteTweetKeepsLegacyMediaWhenEntitySetHasNone(t *testing.T) {
	body := []byte(`{"data": {"home": {"home_timeline_urt": {"instructions": [{"type": "TimelineAddEntries", "entries": [{"entryId": "tweet-410", "content": {"entryType": "TimelineTimelineItem", "itemContent": {"itemType": "TimelineTweet", "tweet_results": {"result": {"__typename": "Tweet", "rest_id": "410", "legacy": {"id_str": "410", "full_text": "preview", "created_at": "Wed Dec 10 12:00:00 +0000 2026", "user_id_str": "42", "entities": {"user_mentions": [], "urls": [], "media": [{"id": 1, "id_str": "mLegacy", "url": "https://t.co/m1", "type": "photo", "media_url_https": "https://pbs.twimg.com/media/legacy.jpg"}]}}, "note_tweet": {"is_expandable": true, "note_tweet_results": {"result": {"text": "complete text", "entity_set": {"user_mentions": [], "urls": []}}}}, "core": {"user_results": {"result": {"rest_id": "42", "legacy": {"id_str": "42", "name": "Alice", "screen_name": "alice"}}}}}}}}}]}]}}}}`)
	page, err := ParseTimelinePage(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 1 {
		t.Fatalf("posts = %d, want 1", len(page.Posts))
	}
	p := page.Posts[0]
	if p.Text != "complete text" {
		t.Fatalf("Text = %q, want note text", p.Text)
	}
	if len(p.Media) != 1 || p.Media[0].IDStr != "mLegacy" {
		t.Fatalf("Media = %+v, want legacy media preserved", p.Media)
	}
}

// A tweet carrying only promotedMetadata (no display-type/entryId marker)
// must still be dropped: no ads, ever.
func TestParseDropsPromotedMetadataOnly(t *testing.T) {
	body := []byte(`{"data": {"home": {"home_timeline_urt": {"instructions": [{"type": "TimelineAddEntries", "entries": [{"entryId": "tweet-900", "content": {"entryType": "TimelineTimelineItem", "itemContent": {"itemType": "TimelineTweet", "tweet_results": {"result": {"__typename": "Tweet", "rest_id": "900", "legacy": {"id_str": "900", "full_text": "Buy things!", "created_at": "Wed Dec 10 12:00:00 +0000 2026", "user_id_str": "555"}, "core": {"user_results": {"result": {"rest_id": "555", "legacy": {"id_str": "555", "name": "Ad Bot", "screen_name": "adbot"}}}}}}, "promotedMetadata": {"advertiser_results": {"result": {"__typename": "Advertiser", "rest_id": "999"}}}}}}]}]}}}}`)
	page, err := ParseTimelinePage(body)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range page.Posts {
		if p.ID == "900" {
			t.Fatalf("promotedMetadata-only post leaked: %+v", p)
		}
	}
}
