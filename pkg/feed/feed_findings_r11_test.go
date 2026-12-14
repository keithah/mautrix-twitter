// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-11 findings (feed package):
// extended media on note posts keeps note-coordinate indices so
// the converter removes the t.co link from the caption.

package feed

import (
	"testing"
	"time"
)

func TestParseNoteExtendedMediaKeepsNoteIndices(t *testing.T) {
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	_ = at
	legacy := map[string]any{
		"id_str": "801", "full_text": "preview trunc…", "created_at": "Wed Dec 10 12:00:00 +0000 2026", "user_id_str": "42",
		"entities": map[string]any{
			"user_mentions": []any{}, "urls": []any{},
			"media": []any{map[string]any{
				"id": 1, "id_str": "m1", "url": "https://t.co/m1", "type": "photo",
				"media_url_https": "https://pbs.twimg.com/media/1.jpg",
				"indices":         []any{0, 5},
			}},
		},
		"extended_entities": map[string]any{
			"media": []any{map[string]any{
				"id": 2, "id_str": "m2", "url": "https://t.co/m2", "type": "photo",
				"media_url_https": "https://pbs.twimg.com/media/2.jpg",
				"indices":         []any{0, 5},
			}},
		},
	}
	// entity_set media indices point into the note text: the t.co
	// token sits at runes 12..24 of the note caption.
	note := map[string]any{
		"text": "look at this https://t.co/m2 now please",
		"entity_set": map[string]any{
			"user_mentions": []any{}, "hashtags": []any{}, "symbols": []any{},
			"urls": []any{},
			"media": []any{map[string]any{
				"id": 2, "id_str": "m2", "url": "https://t.co/m2", "type": "photo",
				"media_url_https": "https://pbs.twimg.com/media/2.jpg",
				"indices":         []any{13, 25},
			}},
		},
	}
	tweet := map[string]any{"__typename": "Tweet", "rest_id": "801", "legacy": legacy, "core": baseCore(),
		"note_tweet": map[string]any{"note_tweet_results": map[string]any{"result": note}}}
	page, err := ParseTimelinePage(mustJSON(t, tweet))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 1 {
		t.Fatalf("posts = %d, want 1", len(page.Posts))
	}
	p := page.Posts[0]
	if len(p.Media) != 1 {
		t.Fatalf("media = %d, want 1", len(p.Media))
	}
	if len(p.Media[0].Indices) != 2 || p.Media[0].Indices[0] != 13 || p.Media[0].Indices[1] != 25 {
		t.Fatalf("media indices = %v, want note coordinates [13 25]", p.Media[0].Indices)
	}
	// Sanity: those indices really locate the link in the note text.
	// "look at this https://t.co/m2..." — the link starts at rune 13.
	runes := []rune(p.Text)
	if string(runes[13:25]) != "https://t.co" {
		t.Fatalf("indices do not locate link: %q (indices %v)", string(runes[13:25]), p.Media[0].Indices)
	}
	if p.Media[0].Indices[0] != 13 || p.Media[0].Indices[1] != 25 {
		t.Fatalf("media indices = %v, want note coordinates [13 25]", p.Media[0].Indices)
	}
}
