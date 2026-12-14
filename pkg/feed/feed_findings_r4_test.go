// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-4 findings (feed package):
// original_info width/height keys.

package feed

import (
	"testing"
)

func TestParseReadsOriginalInfoWidthHeight(t *testing.T) {
	legacy := map[string]any{
		"id_str": "600", "full_text": "pic", "created_at": "Wed Dec 10 12:00:00 +0000 2026", "user_id_str": "42",
		"entities": map[string]any{
			"user_mentions": []any{}, "urls": []any{},
			"media": []any{
				map[string]any{
					"id": 1, "id_str": "m1", "url": "https://t.co/m1", "type": "photo",
					"media_url_https": "https://pbs.twimg.com/media/1.jpg",
					"original_info":   map[string]any{"width": 1200, "height": 800, "focus_rects": []any{}},
				},
			},
		},
	}
	tweet := map[string]any{"__typename": "Tweet", "rest_id": "600", "legacy": legacy, "core": baseCore()}
	body := mustJSON(t, tweet)
	page, err := ParseTimelinePage(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 1 || len(page.Posts[0].Media) != 1 {
		t.Fatalf("posts/media = %+v", page.Posts)
	}
	oi := page.Posts[0].Media[0].OriginalInfo
	if oi.Width != 1200 || oi.Height != 800 {
		t.Fatalf("original_info = %+v, want 1200x800 (width/height keys)", oi)
	}
}
