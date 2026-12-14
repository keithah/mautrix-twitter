// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-3 findings (feed package):
// extended_entities media, TweetWithVisibilityResults unwrap.

package feed

import (
	"encoding/json"
	"testing"
)

func mustJSON(t *testing.T, tweet map[string]any) []byte {
	t.Helper()
	ic := map[string]any{"itemType": "TimelineTweet", "tweet_results": map[string]any{"result": tweet}}
	eid, _ := tweet["rest_id"].(string)
	if eid == "" {
		eid = "vis"
	}
	entry := map[string]any{"entryId": "tweet-" + eid, "content": map[string]any{"entryType": "TimelineTimelineItem", "itemContent": ic}}
	body, err := json.Marshal(map[string]any{"data": map[string]any{"home": map[string]any{"home_timeline_urt": map[string]any{"instructions": []any{map[string]any{"type": "TimelineAddEntries", "entries": []any{entry}}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func baseLegacy(extra map[string]any) map[string]any {
	legacy := map[string]any{
		"id_str": "500", "full_text": "two pics", "created_at": "Wed Dec 10 12:00:00 +0000 2026", "user_id_str": "42",
		"entities": map[string]any{"user_mentions": []any{}, "urls": []any{}, "media": []any{
			map[string]any{"id": 1, "id_str": "m1", "url": "https://t.co/m1", "type": "photo", "media_url_https": "https://pbs.twimg.com/media/1.jpg"},
		}},
	}
	for k, v := range extra {
		legacy[k] = v
	}
	return legacy
}

func baseCore() map[string]any {
	return map[string]any{"user_results": map[string]any{"result": map[string]any{
		"rest_id": "42", "legacy": map[string]any{"id_str": "42", "name": "Alice", "screen_name": "alice"},
	}}}
}

// Multi-photo/video posts: full attachment list lives in
// legacy.extended_entities.media; entities.media may hold only a preview.
func TestParseUsesExtendedEntitiesMedia(t *testing.T) {
	legacy := baseLegacy(map[string]any{
		"extended_entities": map[string]any{"media": []any{
			map[string]any{"id": 1, "id_str": "m1", "url": "https://t.co/m1", "type": "photo", "media_url_https": "https://pbs.twimg.com/media/1.jpg"},
			map[string]any{"id": 2, "id_str": "m2", "url": "https://t.co/m2", "type": "video", "media_url_https": "https://pbs.twimg.com/media/2.jpg"},
			map[string]any{"id": 3, "id_str": "m3", "url": "https://t.co/m3", "type": "photo", "media_url_https": "https://pbs.twimg.com/media/3.jpg"},
		}},
	})
	tweet := map[string]any{"__typename": "Tweet", "rest_id": "500", "legacy": legacy, "core": baseCore()}
	page, err := ParseTimelinePage(mustJSON(t, tweet))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 1 {
		t.Fatalf("posts = %d, want 1", len(page.Posts))
	}
	p := page.Posts[0]
	if len(p.Media) != 3 {
		t.Fatalf("media = %d, want 3 from extended_entities (%+v)", len(p.Media), p.Media)
	}
	if p.Media[1].Type != "video" {
		t.Fatalf("media[1].Type = %q, want video", p.Media[1].Type)
	}
}

// TweetWithVisibilityResults wraps the real tweet under `tweet`.
func TestParseUnwrapsTweetWithVisibilityResults(t *testing.T) {
	inner := map[string]any{"__typename": "Tweet", "rest_id": "501",
		"legacy": map[string]any{"id_str": "501", "full_text": "visible only to followers", "created_at": "Wed Dec 10 12:00:00 +0000 2026", "user_id_str": "42"},
		"core":   baseCore()}
	tweet := map[string]any{"__typename": "TweetWithVisibilityResults", "tweet": inner}
	page, err := ParseTimelinePage(mustJSON(t, tweet))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 1 {
		t.Fatalf("posts = %d, want 1 (visibility wrapper unwrapped)", len(page.Posts))
	}
	if page.Posts[0].ID != "501" || page.Posts[0].Text != "visible only to followers" {
		t.Fatalf("post = %+v", page.Posts[0])
	}
}

// Tombstone inside the wrapper must still be rejected.
func TestParseRejectsTombstoneInVisibilityWrapper(t *testing.T) {
	inner := map[string]any{"__typename": "TweetTombstone", "rest_id": "502"}
	tweet := map[string]any{"__typename": "TweetWithVisibilityResults", "tweet": inner}
	page, err := ParseTimelinePage(mustJSON(t, tweet))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 0 {
		t.Fatalf("posts = %d, want 0 (tombstone)", len(page.Posts))
	}
}
