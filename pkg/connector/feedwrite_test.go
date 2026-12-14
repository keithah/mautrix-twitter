// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package connector

import "testing"

func TestFeedReplyTarget(t *testing.T) {
	cases := []struct {
		name       string
		portalID   string
		threadRoot string
		replyTo    string
		wantID     string
		wantOK     bool
	}{
		{"home top-level", feedPortalPrefixHome, "", "", "", true},
		{"breakout bare rejected", feedPortalPrefixAuthor + "42", "", "", "", false},
		{"thread root scoped", feedPortalPrefixAuthor + "42", "feed/author/42/777", "", "777", true},
		{"thread root beats reply", feedPortalPrefixHome, "111", "222", "111", true},
		{"reply scoped", feedPortalPrefixHome, "", "feed/home/333", "333", true},
		{"reply bare", feedPortalPrefixHome, "", "444", "444", true},
	}
	for _, c := range cases {
		gotID, ok := feedReplyTarget(c.portalID, c.threadRoot, c.replyTo)
		if ok != c.wantOK || gotID != c.wantID {
			t.Errorf("%s: feedReplyTarget(%q,%q,%q) = (%q,%v), want (%q,%v)",
				c.name, c.portalID, c.threadRoot, c.replyTo, gotID, ok, c.wantID, c.wantOK)
		}
	}
}

func TestFeedComposedText(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		replyTo string
		want    string
	}{
		{
			"plain passthrough",
			"hello world", "",
			"hello world",
		},
		{
			"parent quote + link line stripped",
			"> @alice: parent text\n> https://x.com/alice/status/555\nmy reply\nhttps://x.com/alice https://x.com/alice/status/555",
			"555",
			"my reply",
		},
		{
			"bare replying-to fallback stripped",
			"Replying to https://x.com/i/status/555\nmy reply",
			"555",
			"my reply",
		},
		{
			"quote for other tweet kept",
			"> @bob: someone else\nmy reply",
			"555",
			"> @bob: someone else\nmy reply",
		},
		{
			"single link line stripped",
			"check this\nhttps://x.com/i/status/999",
			"",
			"check this",
		},
		{
			"forwarded-by stripped",
			"repost text\nhttps://x.com/i/status/999\n↷ Forwarded by Carol",
			"",
			"repost text",
		},
		{
			"user url line alone not stripped when not x.com",
			"see https://example.com/page",
			"",
			"see https://example.com/page",
		},
		{
			"only decorations becomes empty",
			"> @alice: hi\n> https://x.com/alice/status/555\nhttps://x.com/alice https://x.com/alice/status/555",
			"555",
			"",
		},
	}
	for _, c := range cases {
		if got := feedComposedText(c.body, c.replyTo); got != c.want {
			t.Errorf("%s: feedComposedText = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestIsLikeEmoji(t *testing.T) {
	if !isLikeEmoji("❤️") {
		t.Error("qualified heart must be a like")
	}
	if !isLikeEmoji("❤") {
		t.Error("bare heart must be a like")
	}
	for _, e := range []string{"🔥", "👍", "😂", ""} {
		if isLikeEmoji(e) {
			t.Errorf("%q must not be a like", e)
		}
	}
}

func TestIsFeedURLLine(t *testing.T) {
	if !isFeedURLLine("https://x.com/alice https://x.com/alice/status/1") {
		t.Error("two x.com urls must match")
	}
	if !isFeedURLLine("https://x.com/i/status/1") {
		t.Error("single x.com url must match")
	}
	if isFeedURLLine("https://x.com/alice and more text") {
		t.Error("url plus words must not match")
	}
	if isFeedURLLine("hello") {
		t.Error("plain text must not match")
	}
}
