// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package feed

import (
	"testing"
	"time"
)

// fixturePage is a trimmed HomeLatestTimeline response: newest-first wire
// order (as X returns), one promoted entry, one retweet, top/bottom cursors.
const fixturePage = `{"data": {"home": {"home_timeline_urt": {"instructions": [{"type": "TimelineAddEntries", "entries": [{"entryId": "tweet-promoted-1", "content": {"entryType": "TimelineTimelineItem", "itemContent": {"itemType": "TimelineTweet", "tweet_results": {"result": {"__typename": "Tweet", "rest_id": "900", "legacy": {"id_str": "900", "full_text": "Buy things!", "created_at": "Wed Dec 10 12:00:00 +0000 2026", "user_id_str": "555"}, "core": {"user_results": {"result": {"rest_id": "555", "legacy": {"id_str": "555", "name": "Ad Bot", "screen_name": "adbot"}}}}}}, "tweetDisplayType": "Promoted"}}}, {"entryId": "tweet-200", "content": {"entryType": "TimelineTimelineItem", "itemContent": {"itemType": "TimelineTweet", "tweet_results": {"result": {"__typename": "Tweet", "rest_id": "200", "legacy": {"id_str": "200", "full_text": "second newest", "created_at": "Wed Dec 10 11:00:00 +0000 2026", "user_id_str": "42", "entities": {"user_mentions": [], "urls": [], "media": [{"id": 1, "id_str": "m1", "url": "https://t.co/m1", "expanded_url": "https://pbs.twimg.com/media/x.jpg", "display_url": "pic.twitter.com/x", "type": "photo", "indices": [14, 35], "sizes": {"large": {"w": 100, "h": 50, "resize": "fit"}}, "original_info": {"width": 100, "height": 50, "url": "https://pbs.twimg.com/media/x.jpg"}}]}}, "core": {"user_results": {"result": {"rest_id": "42", "legacy": {"id_str": "42", "name": "Alice", "screen_name": "alice", "profile_image_url_https": "https://pbs.twimg.com/profile_images/a.jpg"}}}}}}}}}, {"entryId": "tweet-100", "content": {"entryType": "TimelineTimelineItem", "itemContent": {"itemType": "TimelineTweet", "tweet_results": {"result": {"__typename": "Tweet", "rest_id": "100", "legacy": {"id_str": "100", "full_text": "@bob hello", "created_at": "Wed Dec 10 10:00:00 +0000 2026", "user_id_str": "43", "entities": {"user_mentions": [{"id": 44, "id_str": "44", "name": "Bob", "screen_name": "bob", "indices": [0, 4]}], "urls": []}, "in_reply_to_status_id_str": "99"}, "core": {"user_results": {"result": {"rest_id": "43", "legacy": {"id_str": "43", "name": "Carol", "screen_name": "carol"}}}}}}}}}, {"entryId": "cursor-bottom-1", "content": {"entryType": "TimelineTimelineCursor", "cursorType": "Bottom", "value": "BOTTOM123"}}, {"entryId": "cursor-top-1", "content": {"entryType": "TimelineTimelineCursor", "cursorType": "Top", "value": "TOP456"}}]}, {"type": "TimelineAddEntries", "entries": [{"entryId": "tweet-300", "content": {"entryType": "TimelineTimelineItem", "itemContent": {"itemType": "TimelineTweet", "tweet_results": {"result": {"__typename": "Tweet", "rest_id": "300", "legacy": {"id_str": "300", "full_text": "RT @alice: second newest", "created_at": "Wed Dec 10 11:30:00 +0000 2026", "user_id_str": "77", "retweeted_status_result": {"result": {"__typename": "Tweet", "rest_id": "200", "legacy": {"id_str": "200", "full_text": "second newest", "created_at": "Wed Dec 10 11:00:00 +0000 2026", "user_id_str": "42", "entities": {"media": [{"id": 1, "id_str": "m1", "url": "https://t.co/m1", "type": "photo", "media_url_https": "https://pbs.twimg.com/media/x.jpg"}]}}, "core": {"user_results": {"result": {"rest_id": "42", "legacy": {"id_str": "42", "name": "Alice", "screen_name": "alice", "profile_image_url_https": "https://pbs.twimg.com/profile_images/a.jpg"}}}}}}}, "core": {"user_results": {"result": {"rest_id": "77", "legacy": {"id_str": "77", "name": "Dan", "screen_name": "dan"}}}}}}}}}]}]}}}}`

func TestParseTimelinePageDropsPromotedAndSorts(t *testing.T) {
	page, err := ParseTimelinePage([]byte(fixturePage))
	if err != nil {
		t.Fatal(err)
	}
	if page.RawCount != 6 {
		t.Fatalf("RawCount = %d, want 6 (3 tweets + promoted + 2 cursors)", page.RawCount)
	}
	if page.TopCursor != "TOP456" || page.BottomCursor != "BOTTOM123" {
		t.Fatalf("cursors: top=%q bottom=%q", page.TopCursor, page.BottomCursor)
	}
	if len(page.Posts) != 3 {
		t.Fatalf("posts = %d, want 3 (promoted dropped): %+v", len(page.Posts), page.Posts)
	}
	for _, p := range page.Posts {
		if p.ID == "900" || p.Promoted {
			t.Fatalf("promoted post leaked: %+v", p)
		}
	}
	// Oldest-first order: 100 (10:00), 200 (11:00), 300 (11:30 repost).
	want := []string{"100", "200", "300"}
	for i, w := range want {
		if page.Posts[i].ID != w {
			t.Fatalf("posts[%d].ID = %q, want %q (all: %v)", i, page.Posts[i].ID, w, page.Posts)
		}
	}
	carol := page.Posts[0]
	if !carol.IsReply || carol.ReplyToID != "99" {
		t.Fatalf("reply not detected: %+v", carol)
	}
	if carol.Author == nil || carol.Author.ScreenName != "carol" || carol.AuthorID != "43" {
		t.Fatalf("author wrong: %+v", carol.Author)
	}
	alice := page.Posts[1]
	if len(alice.Media) != 1 || alice.Media[0].Type != "photo" {
		t.Fatalf("media wrong: %+v", alice.Media)
	}
	repost := page.Posts[2]
	if !repost.IsRepost || repost.RepostOf == nil || repost.RepostOf.ID != "200" {
		t.Fatalf("repost not unwrapped: %+v", repost)
	}
	// ToMessageData for the repost forwards the original content.
	msg := repost.ToMessageData()
	if !msg.Forwarded || msg.SenderID != "42" || len(msg.Attachments) != 1 || msg.Attachments[0].Photo == nil {
		t.Fatalf("repost MessageData wrong: %+v", msg)
	}
}

func TestVariablesFilter(t *testing.T) {
	page, err := ParseTimelinePage([]byte(fixturePage))
	if err != nil {
		t.Fatal(err)
	}
	noReplies := false
	v := &Variables{
		BlockedUsers:   []string{"@carol"},
		IncludeReplies: &noReplies,
	}
	got := v.Filter(page.Posts)
	// carol blocked (drops 100); reply toggle would drop 100 too.
	// alice's post (200) and dan's repost of it (300) remain.
	if len(got) != 2 || got[0].ID != "200" || got[1].ID != "300" {
		t.Fatalf("filtered = %+v, want 200+300", got)
	}
	kw := &Variables{BlockedUsers: []string{"43"}}
	got = kw.Filter(page.Posts)
	// carol (100) blocked by numeric id.
	if len(got) != 2 || got[0].ID != "200" || got[1].ID != "300" {
		t.Fatalf("blocked filtered = %+v, want 200+300", got)
	}
}

func TestParseErrors(t *testing.T) {
	if _, err := ParseTimelinePage([]byte(`{"errors":[{"message":"bad"}]}`)); err == nil {
		t.Fatal("expected GraphQL error to surface")
	}
	if _, err := ParseTimelinePage([]byte(`not json`)); err == nil {
		t.Fatal("expected invalid JSON error")
	}
}

func TestCreatedAtParsed(t *testing.T) {
	page, err := ParseTimelinePage([]byte(fixturePage))
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	if !page.Posts[0].CreatedAt.Equal(want) {
		t.Fatalf("CreatedAt = %v, want %v", page.Posts[0].CreatedAt, want)
	}
}

func TestOnlyFollowedFilter(t *testing.T) {
	tru, fls := true, false
	posts := []*Post{
		{ID: "1", AuthorFollowing: &tru},
		{ID: "2", AuthorFollowing: &fls},
		{ID: "3"}, // unknown flag — kept
		{ID: "4", IsRepost: true, RepostOf: &Post{ID: "5", AuthorFollowing: &fls}}, // suggested original
		{ID: "6", IsRepost: true, RepostOf: &Post{ID: "7", AuthorFollowing: &tru}},
	}
	v := &Variables{OnlyFollowed: &tru}
	got := v.Filter(posts)
	want := []string{"1", "3", "6"}
	if len(got) != len(want) {
		t.Fatalf("only_followed filter kept %d posts, want %d (%v)", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].ID != w {
			t.Fatalf("got[%d].ID = %q, want %q", i, got[i].ID, w)
		}
	}
	// Default (unset) keeps everything.
	if all := (&Variables{}).Filter(posts); len(all) != len(posts) {
		t.Fatalf("default filter dropped posts: %d of %d", len(all), len(posts))
	}
}

func TestParseThreadModule(t *testing.T) {
	body := []byte(`{"data":{"home":{"home_timeline_urt":{"instructions":[{"type":"TimelineAddEntries","entries":[{"entryId":"home-conversation-500","content":{"entryType":"TimelineTimelineModule","items":[{"item":{"itemContent":{"itemType":"TimelineTweet","tweet_results":{"result":{"__typename":"Tweet","rest_id":"500","legacy":{"id_str":"500","full_text":"root post","created_at":"Wed Dec 10 10:00:00 +0000 2026","user_id_str":"42","conversation_id_str":"500"},"core":{"user_results":{"result":{"rest_id":"42","legacy":{"id_str":"42","name":"Alice","screen_name":"alice"}}}}}}}}},{"item":{"itemContent":{"itemType":"TimelineTweet","tweet_results":{"result":{"__typename":"Tweet","rest_id":"501","legacy":{"id_str":"501","full_text":"thread reply","created_at":"Wed Dec 10 10:01:00 +0000 2026","user_id_str":"42","conversation_id_str":"500","in_reply_to_status_id_str":"500"},"core":{"user_results":{"result":{"rest_id":"42","legacy":{"id_str":"42","name":"Alice","screen_name":"alice"}}}}}}}}}]}}]}]}}}}`)
	page, err := ParseTimelinePage(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 2 {
		t.Fatalf("posts = %d, want 2 (module items): %+v", len(page.Posts), page.Posts)
	}
	root, reply := page.Posts[0], page.Posts[1]
	if root.ID != "500" || reply.ID != "501" {
		t.Fatalf("order wrong: %q, %q", root.ID, reply.ID)
	}
	for _, p := range page.Posts {
		if !p.InThreadModule || p.ConversationID != "500" {
			t.Fatalf("thread fields wrong for %s: inModule=%v conv=%q", p.ID, p.InThreadModule, p.ConversationID)
		}
	}
	if !reply.IsReply || reply.ReplyToID != "500" {
		t.Fatalf("reply link wrong: isReply=%v replyTo=%q", reply.IsReply, reply.ReplyToID)
	}
}

// TestParseThreadModuleWrongSuffixRootsByReplyLink pins the live
// bug (Keith: "IG threads, X doesn't"): the entryId suffix carried
// the NEWEST post's ID (2132222337944887791, which replies to the
// older 2132222336002916386), so replies threaded under their own
// child. The root must come from the items' reply links.
func TestParseThreadModuleWrongSuffixRootsByReplyLink(t *testing.T) {
	body := []byte(`{"data":{"home":{"home_timeline_urt":{"instructions":[{"type":"TimelineAddEntries","entries":[{"entryId":"home-conversation-903","content":{"entryType":"TimelineTimelineModule","items":[{"item":{"itemContent":{"itemType":"TimelineTweet","tweet_results":{"result":{"__typename":"Tweet","rest_id":"900","legacy":{"id_str":"900","full_text":"root post","created_at":"Wed Dec 10 10:00:00 +0000 2026","user_id_str":"42","conversation_id_str":"903"},"core":{"user_results":{"result":{"rest_id":"42","legacy":{"id_str":"42","name":"Alice","screen_name":"alice"}}}}}}}}},{"item":{"itemContent":{"itemType":"TimelineTweet","tweet_results":{"result":{"__typename":"Tweet","rest_id":"901","legacy":{"id_str":"901","full_text":"second","created_at":"Wed Dec 10 10:01:00 +0000 2026","user_id_str":"42","conversation_id_str":"903","in_reply_to_status_id_str":"900"},"core":{"user_results":{"result":{"rest_id":"42","legacy":{"id_str":"42","name":"Alice","screen_name":"alice"}}}}}}}}},{"item":{"itemContent":{"itemType":"TimelineTweet","tweet_results":{"result":{"__typename":"Tweet","rest_id":"903","legacy":{"id_str":"903","full_text":"newest child","created_at":"Wed Dec 10 10:02:00 +0000 2026","user_id_str":"42","conversation_id_str":"903","in_reply_to_status_id_str":"901"},"core":{"user_results":{"result":{"rest_id":"42","legacy":{"id_str":"42","name":"Alice","screen_name":"alice"}}}}}}}}}]}}]}]}}}}`)
	page, err := ParseTimelinePage(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 3 {
		t.Fatalf("posts = %d, want 3: %+v", len(page.Posts), page.Posts)
	}
	for _, p := range page.Posts {
		if p.ConversationID != "900" {
			t.Fatalf("post %s ConversationID = %q, want reply-link root 900 (entryId suffix 903/thread conv id must not win)", p.ID, p.ConversationID)
		}
	}
}

// TestModuleRootIDFallbacks pins the cycle/truncated-head cases:
// every item replies to another in-bundle item (cycle) or the
// head replies outside the bundle (truncated) — the walk must
// return "" for a cycle and the outside-replying head otherwise.
func TestModuleRootIDFallbacks(t *testing.T) {
	cycle := []*Post{
		{ID: "1", ReplyToID: "2"},
		{ID: "2", ReplyToID: "1"},
	}
	if got := moduleRootID(cycle); got != "" {
		t.Fatalf("cycle root = %q, want empty", got)
	}
	truncated := []*Post{
		{ID: "10", ReplyToID: "99"}, // parent 99 not in bundle
		{ID: "11", ReplyToID: "10"},
	}
	if got := moduleRootID(truncated); got != "10" {
		t.Fatalf("truncated-head root = %q, want 10", got)
	}
	selfReply := []*Post{
		{ID: "20", ReplyToID: "20"},
		{ID: "21", ReplyToID: "20"},
	}
	if got := moduleRootID(selfReply); got == "21" {
		t.Fatal("self-replying head must not resolve to its child")
	}
}
