// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-5 findings (feed package):
// repost-of-unparseable-original rejection, note-tweet media indices.

package feed

import (
	"encoding/json"
	"testing"
)

// A repost whose original is a tombstone (unparseable) must be
// rejected outright, not degraded to a preview post that slips past
// include_reposts=false.
func TestParseRejectsRepostOfTombstone(t *testing.T) {
	legacy := map[string]any{
		"id_str": "700", "full_text": "RT @alice: gone", "created_at": "Wed Dec 10 12:00:00 +0000 2026", "user_id_str": "77",
		"retweeted_status_result": map[string]any{"result": map[string]any{"__typename": "TweetTombstone", "rest_id": "200"}},
	}
	tweet := map[string]any{"__typename": "Tweet", "rest_id": "700", "legacy": legacy, "core": map[string]any{
		"user_results": map[string]any{"result": map[string]any{"rest_id": "77", "legacy": map[string]any{"id_str": "77", "name": "Bob", "screen_name": "bob"}}},
	}}
	body := mustJSON(t, tweet)
	page, err := ParseTimelinePage(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 0 {
		t.Fatalf("posts = %d, want 0 (repost of tombstone rejected)", len(page.Posts))
	}
}

// Media copied from legacy entities onto a note tweet must not carry
// indices into the (discarded) preview text.
func TestParseClearsMediaIndicesOnNoteText(t *testing.T) {
	legacy := map[string]any{
		"id_str": "701", "full_text": "preview trunc…", "created_at": "Wed Dec 10 12:00:00 +0000 2026", "user_id_str": "42",
		"entities": map[string]any{
			"user_mentions": []any{}, "urls": []any{},
			"media": []any{map[string]any{
				"id": 1, "id_str": "m1", "url": "https://t.co/m1", "type": "photo",
				"media_url_https": "https://pbs.twimg.com/media/1.jpg",
				"indices":         []any{0, 5},
			}},
		},
	}
	note := map[string]any{
		"text": "the full note text here",
		"entity_set": map[string]any{
			"user_mentions": []any{}, "urls": []any{}, "hashtags": []any{}, "symbols": []any{},
			// no media in entity_set: legacy fallback path
		},
	}
	tweet := map[string]any{"__typename": "Tweet", "rest_id": "701", "legacy": legacy, "core": baseCore(),
		"note_tweet": map[string]any{"note_tweet_results": map[string]any{"result": note}}}
	raw, err := json.Marshal(tweet)
	if err != nil {
		t.Fatal(err)
	}
	_ = raw
	body := mustJSON(t, tweet)
	page, err := ParseTimelinePage(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 1 {
		t.Fatalf("posts = %d, want 1", len(page.Posts))
	}
	p := page.Posts[0]
	if p.Text != "the full note text here" {
		t.Fatalf("text = %q, want note full text", p.Text)
	}
	if len(p.Media) != 1 {
		t.Fatalf("media = %d, want 1 (legacy fallback)", len(p.Media))
	}
	if len(p.Media[0].Indices) != 0 {
		t.Fatalf("media indices = %v, want cleared (they pointed into preview text)", p.Media[0].Indices)
	}
}
