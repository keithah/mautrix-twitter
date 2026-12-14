// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-8 findings (feed package):
// note posts without entity_set must not inherit legacy preview
// entity offsets against the full note text.

package feed

import "testing"

func TestParseNoteWithoutEntitySetDropsLegacyEntities(t *testing.T) {
	legacy := map[string]any{
		"id_str": "800", "full_text": "preview trunc…", "created_at": "Wed Dec 10 12:00:00 +0000 2026", "user_id_str": "42",
		"entities": map[string]any{
			"user_mentions": []any{},
			"urls": []any{map[string]any{
				"url": "https://t.co/x", "expanded_url": "https://example.com/really/long/article",
				"display_url": "example.com", "indices": []any{8, 19},
			}},
			"media": []any{map[string]any{
				"id": 1, "id_str": "m1", "url": "https://t.co/m1", "type": "photo",
				"media_url_https": "https://pbs.twimg.com/media/1.jpg",
				"indices":         []any{0, 5},
			}},
		},
	}
	// Note text present, entity_set absent entirely.
	note := map[string]any{"text": "the full note caption text with more words here"}
	tweet := map[string]any{"__typename": "Tweet", "rest_id": "800", "legacy": legacy, "core": baseCore(),
		"note_tweet": map[string]any{"note_tweet_results": map[string]any{"result": note}}}
	page, err := ParseTimelinePage(mustJSON(t, tweet))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 1 {
		t.Fatalf("posts = %d, want 1", len(page.Posts))
	}
	p := page.Posts[0]
	if p.Text != "the full note caption text with more words here" {
		t.Fatalf("text = %q, want note text", p.Text)
	}
	// Legacy entities index the preview, not the note text: no
	// entities may be attached for conversion to apply.
	if p.Entities != nil && (len(p.Entities.URLs) > 0 || len(p.Entities.UserMentions) > 0) {
		t.Fatalf("legacy preview entities leaked into note post: %+v", p.Entities)
	}
	// Media survives (attachments), with preview indices cleared.
	if len(p.Media) != 1 {
		t.Fatalf("media = %d, want 1 (attachment must survive)", len(p.Media))
	}
	if len(p.Media[0].Indices) != 0 {
		t.Fatalf("media indices = %v, want cleared", p.Media[0].Indices)
	}
}
