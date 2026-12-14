// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit findings on the X feed branch:
// note_tweet long-form text, per-portal message identity, and poll
// catch-up pagination helpers.

package feed

import (
	"testing"
	"time"
)

func mustTime(s string) time.Time {
	t, err := time.Parse(tweetDateLayout, s)
	if err != nil {
		panic(err)
	}
	return t
}

// Long-form (note) tweets: the complete text lives in
// note_tweet.note_tweet_results.result.text with entities in entity_set;
// legacy.full_text is a truncated preview.
func TestParseNoteTweetUsesFullTextAndEntities(t *testing.T) {
	body := []byte(`{"data":{"home":{"home_timeline_urt":{"instructions":[{"type":"TimelineAddEntries","entries":[{"entryId":"tweet-400","content":{"entryType":"TimelineTimelineItem","itemContent":{"itemType":"TimelineTweet","tweet_results":{"result":{"__typename":"Tweet","rest_id":"400","legacy":{"id_str":"400","full_text":"preview trunc\u2026","created_at":"Wed Dec 10 12:00:00 +0000 2026","user_id_str":"42","entities":{"user_mentions":[],"urls":[],"media":[]}},"note_tweet":{"is_expandable":true,"note_tweet_results":{"result":{"text":"the complete long-form text here","entity_set":{"user_mentions":[{"id_str":"44","screen_name":"bob","indices":[4,8]}],"urls":[{"display_url":"example.com","expanded_url":"https://example.com/a","url":"https://t.co/abc","indices":[33,46]}],"media":[{"id":1,"id_str":"m9","url":"https://t.co/m9","type":"photo","media_url_https":"https://pbs.twimg.com/media/y.jpg"}]}}}},"core":{"user_results":{"result":{"rest_id":"42","legacy":{"id_str":"42","name":"Alice","screen_name":"alice"}}}}}}}}}]}]}}}}`)
	page, err := ParseTimelinePage(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 1 {
		t.Fatalf("posts = %d, want 1", len(page.Posts))
	}
	p := page.Posts[0]
	if p.Text != "the complete long-form text here" {
		t.Fatalf("Text = %q, want note_tweet full text", p.Text)
	}
	if p.Entities == nil {
		t.Fatal("Entities nil, want entity_set")
	}
	if len(p.Media) != 1 || p.Media[0].IDStr != "m9" {
		t.Fatalf("Media = %+v, want entity_set media m9", p.Media)
	}
	found := false
	for _, u := range p.Entities.URLs {
		if u.ExpandedURL == "https://example.com/a" {
			found = true
		}
	}
	if !found {
		t.Fatalf("URLs = %+v, want entity_set url", p.Entities.URLs)
	}
}
