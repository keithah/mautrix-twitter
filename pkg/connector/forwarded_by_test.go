// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Tests for the forwarded-by attribution on reposts: the room
// shows the ORIGINAL author as sender, so the reposter must be
// named explicitly ("Forwarded by <name>").

package connector

import (
	"testing"

	"go.mau.fi/mautrix-twitter/pkg/feed"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

func TestReposterDisplayName(t *testing.T) {
	orig := &feed.Post{ID: "200", AuthorID: "42", Author: &types.User{IDStr: "42", Name: "Alice Original", ScreenName: "alice"}}
	share := &feed.Post{ID: "201", AuthorID: "77", IsRepost: true, RepostOf: orig,
		Author: &types.User{IDStr: "77", Name: "Bob Reposter", ScreenName: "bob"}}
	if got := reposterDisplayName(share, ""); got != "Bob Reposter" {
		t.Fatalf("got %q, want Bob Reposter", got)
	}
	// Name absent: @screen_name.
	share.Author = &types.User{IDStr: "77", ScreenName: "bob"}
	if got := reposterDisplayName(share, ""); got != "@bob" {
		t.Fatalf("got %q, want @bob", got)
	}
	// Author record absent: cache, then raw ID.
	share.Author = nil
	if got := reposterDisplayName(share, "Bob Cached"); got != "Bob Cached" {
		t.Fatalf("got %q, want cache fallback", got)
	}
	if got := reposterDisplayName(share, ""); got != "77" {
		t.Fatalf("got %q, want raw ID fallback", got)
	}
	// Non-repost: no line.
	plain := &feed.Post{ID: "300", AuthorID: "42"}
	if got := reposterDisplayName(plain, ""); got != "" {
		t.Fatalf("non-repost got %q, want empty", got)
	}
}

func TestEscapeFeedHTML(t *testing.T) {
	if got := escapeFeedHTML("<b>&\"x\""); got != "&lt;b&gt;&amp;&#34;x&#34;" {
		t.Fatalf("escaped = %q", got)
	}
}
