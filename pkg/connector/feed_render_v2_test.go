// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Tests for feed rendering v2: header line formatting, author
// label resolution, parent-quote blocks, thread-root decisions.

package connector

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.mau.fi/mautrix-twitter/pkg/feed"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
)

func v2Post(id, authorID, screen, name, text string, ts time.Time) *feed.Post {
	return &feed.Post{
		ID: id, AuthorID: authorID, Text: text, CreatedAt: ts,
		Permalink: "https://x.com/" + screen + "/status/" + id,
		Author:    &types.User{IDStr: authorID, ScreenName: screen, Name: name},
	}
}

func TestFeedAuthorLabel(t *testing.T) {
	ts := time.Date(2026, 12, 10, 10, 17, 0, 0, time.UTC)
	p := v2Post("1", "42", "alexk", "Alex Kontorovich", "hi", ts)
	name, handle := feedAuthorLabel(p)
	if name != "Alex Kontorovich" || handle != "alexk" {
		t.Fatalf("label = %q/@%q", name, handle)
	}
	// No display name: handle becomes the name.
	p.Author.Name = ""
	name, handle = feedAuthorLabel(p)
	if name != "@alexk" || handle != "alexk" {
		t.Fatalf("label = %q/@%q", name, handle)
	}
	// No author record: cached name wins (label stays name-only).
	p.Author = nil
	name, handle = feedAuthorLabel(p)
	if name != "42" || handle != "" {
		t.Fatalf("label = %q/@%q", name, handle)
	}
	// Never the (Twitter) suffix.
	for _, s := range []string{name, handle} {
		if strings.Contains(s, "(Twitter)") {
			t.Fatalf("suffix leaked: %q", s)
		}
	}
}

func TestParentQuoteLines(t *testing.T) {
	ts := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	parent := v2Post("100", "55", "carol", "Carol Quoted", "the parent text\nsecond line", ts)
	bodyBlock, htmlBlock, ok := parentQuoteLines(parent, "100", nil)
	if !ok {
		t.Fatal("parent present must render")
	}
	if !strings.Contains(bodyBlock, "> @carol: the parent text") || !strings.Contains(bodyBlock, "> second line") {
		t.Fatalf("body block = %q", bodyBlock)
	}
	if !strings.Contains(bodyBlock, "https://x.com/carol/status/100") {
		t.Fatalf("body block lacks link: %q", bodyBlock)
	}
	if !strings.Contains(htmlBlock, "<blockquote>") || !strings.Contains(htmlBlock, "@carol") {
		t.Fatalf("html block = %q", htmlBlock)
	}
	// Absent parent: fallback line with i/status link.
	bodyBlock, htmlBlock, ok = parentQuoteLines(nil, "100", nil)
	if !ok {
		t.Fatal("fallback must render")
	}
	if !strings.Contains(bodyBlock, "https://x.com/i/status/100") {
		t.Fatalf("fallback lacks link: %q", bodyBlock)
	}
	if !strings.Contains(htmlBlock, "https://x.com/i/status/100") {
		t.Fatalf("fallback html lacks link: %q", htmlBlock)
	}
	// Empty parent ID: nothing.
	if _, _, ok := parentQuoteLines(parent, "", nil); ok {
		t.Fatal("empty parent ID must not render")
	}
}

func TestThreadRootDecisionV2(t *testing.T) {
	cases := []struct {
		name       string
		inModule   bool
		convID     string
		postID     string
		replyTo    string
		resolvable bool
		want       bool
	}{
		{"module reply, root resolvable", true, "100", "101", "100", true, true},
		{"module root itself", true, "100", "100", "", true, false},
		{"lone reply, parent resolvable", false, "100", "101", "100", true, true},
		{"lone reply, parent absent", false, "100", "101", "100", false, false},
		{"no reply at all", false, "101", "101", "", true, false},
		{"lone reply, conv==self but parent resolvable", false, "101", "101", "100", true, true},
	}
	for _, tc := range cases {
		got := threadRootDecision(tc.inModule, tc.convID, tc.postID, tc.replyTo, tc.resolvable)
		if got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func TestResolveProfileURLNeverNumericID(t *testing.T) {
	tc := &TwitterClient{}
	ts := time.Date(2026, 12, 10, 10, 17, 0, 0, time.UTC)
	// Handle on the record: direct profile URL.
	p := v2Post("1", "16347964", "someone", "Someone", "hi", ts)
	if got := tc.resolveProfileURL(p); got != "https://x.com/someone" {
		t.Fatalf("got %q, want https://x.com/someone", got)
	}
	// No handle anywhere: permalink handle part wins; never a bare
	// numeric-ID path (x.com/<id> is a verified 404).
	p.Author = nil
	p.Permalink = "https://x.com/i/status/1"
	if got := tc.resolveProfileURL(p); got != "" {
		t.Fatalf("got %q, want empty (omit link) — never the post URL", got)
	}
	p.Permalink = "https://x.com/realhandle/status/1"
	if got := tc.resolveProfileURL(p); got != "https://x.com/realhandle" {
		t.Fatalf("got %q, want permalink handle", got)
	}
	for _, u := range []string{tc.resolveProfileURL(p)} {
		if u == "https://x.com/16347964" {
			t.Fatal("numeric-ID profile URL must never render")
		}
	}
}

func TestFeedAuthorLabelCacheFallback(t *testing.T) {
	ts := time.Date(2026, 12, 10, 10, 17, 0, 0, time.UTC)
	// Embedded record absent; cache knows the author. Label must
	// resolve from cache — never the raw numeric ID.
	p := v2Post("1", "1876218211", "", "", "hi", ts)
	p.Author = nil
	lookup := func(id string) (string, string) {
		if id == "1876218211" {
			return "The Inventory", "ItsTheInventory"
		}
		return "", ""
	}
	name, handle := feedAuthorLabelLookup(p, lookup)
	if name != "The Inventory" || handle != "ItsTheInventory" {
		t.Fatalf("cache label = %q/@%q, want The Inventory/@ItsTheInventory", name, handle)
	}
	// Embedded handle present, name absent: cache fills the name.
	p.Author = &types.User{IDStr: "1876218211", ScreenName: "ItsTheInventory"}
	name, handle = feedAuthorLabelLookup(p, lookup)
	if name != "The Inventory" || handle != "ItsTheInventory" {
		t.Fatalf("merged label = %q/@%q", name, handle)
	}
	// Cache empty everywhere: numeric fallback remains (honest last resort).
	name, handle = feedAuthorLabelLookup(p, func(string) (string, string) { return "", "" })
	if name != "@ItsTheInventory" || handle != "ItsTheInventory" {
		t.Fatalf("label = %q/@%q", name, handle)
	}
}

func TestQuotedAuthorNameCacheFallback(t *testing.T) {
	p := &feed.Post{ID: "9", AuthorID: "2414834689"} // no embedded record
	got := quotedAuthorNameLookup(p, func(id string) (string, string) {
		return "Some Sharer", "sharer"
	})
	if got != "Some Sharer" {
		t.Fatalf("quoted author = %q, want cache name", got)
	}
	got = quotedAuthorNameLookup(p, func(string) (string, string) { return "", "" })
	if got != "2414834689" {
		t.Fatalf("quoted author = %q, want numeric last resort", got)
	}
}

func TestFeedChatInfoIncludesCachedAuthorMembers(t *testing.T) {
	conn := &TwitterConnector{}
	conn.Config.DisplaynameTemplate = "{{ .DisplayName }} (Twitter)"
	if err := conn.Config.PostProcess(); err != nil {
		t.Fatal(err)
	}
	tc := &TwitterClient{
		connector: conn,
		userCache: map[string]*types.User{
			"42": {IDStr: "42", ScreenName: "alexk", Name: "Alex Kontorovich",
				ProfileImageURLHTTPS: "https://pbs.twimg.com/profile_images/x.jpg"},
			"43": {IDStr: "43"}, // no display info: must be excluded
		}}
	info := tc.feedChatInfo(&bridgev2.Portal{Portal: &database.Portal{Metadata: &PortalMetadata{Feed: &FeedPortalMetadata{Kind: "home", SeenAuthors: []string{"42", "43"}}}}})
	if info == nil || info.Members == nil {
		t.Fatal("feedChatInfo must carry a member list")
	}
	if info.Members.IsFull {
		t.Fatal("feed member list must stay partial (never kick unlisted authors)")
	}
	found := false
	for _, m := range info.Members.MemberMap {
		if string(m.Sender) == "42" {
			found = true
			if m.UserInfo == nil || m.UserInfo.Name == nil || !strings.Contains(*m.UserInfo.Name, "Alex Kontorovich") {
				t.Fatalf("author member UserInfo = %+v", m.UserInfo)
			}
			if m.UserInfo.Avatar == nil || m.UserInfo.Avatar.ID == "" {
				t.Fatalf("author member avatar = %+v", m.UserInfo.Avatar)
			}
		}
		if string(m.Sender) == "43" {
			t.Fatal("author without display info must not be listed")
		}
	}
	if !found {
		t.Fatal("cached author 42 must be listed as a feed room member")
	}
}

func TestReposterCachedName(t *testing.T) {
	tc := &TwitterClient{userCache: map[string]*types.User{
		"814667": {IDStr: "814667", ScreenName: "ryanlackey", Name: "Ryan Lackey"},
		"43":     {IDStr: "43", ScreenName: "onlyhandle"},
	}}
	if got := tc.reposterCachedName("814667"); got != "Ryan Lackey" {
		t.Fatalf("got %q, want Ryan Lackey", got)
	}
	if got := tc.reposterCachedName("43"); got != "@onlyhandle" {
		t.Fatalf("got %q, want @onlyhandle", got)
	}
	if got := tc.reposterCachedName("999999"); got != "" {
		t.Fatalf("cache miss must be empty, got %q", got)
	}
}

// TestConversionDeadlineErr pins RevEngine round-1 #1 + round-2 #2:
// an expired conversion context must produce an error (callers
// record a retry), and a live context must not.
func TestConversionDeadlineErr(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := conversionDeadlineErr(ctx, "123"); err == nil {
		t.Fatal("expired context must error")
	}
	if err := conversionDeadlineErr(context.Background(), "123"); err != nil {
		t.Fatalf("live context must not error: %v", err)
	}
}

// TestForwardedByThroughConversion pins RevEngine finding #16: the
// forwarded-by name resolution uses the merged cache name
// (cache beats handle-only embedded record).
func TestForwardedByThroughConversion(t *testing.T) {
	owner := &TwitterClient{
		connector: &TwitterConnector{},
		userCache: map[string]*types.User{
			"814667": {IDStr: "814667", ScreenName: "ryanlackey", Name: "Ryan Lackey"},
		},
	}
	owner.connector.Config.DisplaynameTemplate = "{{ .DisplayName }} (Twitter)"
	if err := owner.connector.Config.PostProcess(); err != nil {
		t.Fatal(err)
	}
	// Repost whose outer (reposter) record has only a handle; cache
	// has the display name. reposterDisplayName must prefer cache.
	post := v2Post("700", "814667", "ryanlackey", "", "original text", time.Time{})
	post.Author = &types.User{IDStr: "814667", ScreenName: "ryanlackey"}
	post.IsRepost = true
	post.RepostOf = v2Post("701", "42", "alexk", "Alex Kontorovich", "original text", time.Time{})
	got := reposterDisplayName(post, owner.reposterCachedName("814667"))
	if got != "Ryan Lackey" {
		t.Fatalf("Forwarded-by name = %q, want Ryan Lackey (cache beats handle-only)", got)
	}
}

// TestNoHeaderLineInBody pins the header-removal behavior at the
// pure-decoration level: parentQuoteLines never emits an author
// header, and the body link line never leads with a space or a
// name/time header. (Full conversion-level coverage needs
// portal/intent fixtures; the decoration helpers are the unit
// boundary where the header used to be injected.)
func TestNoHeaderLineInBody(t *testing.T) {
	ts := time.Date(2026, 12, 13, 0, 57, 0, 0, time.UTC)
	parent := v2Post("100", "55", "carol", "Carol Quoted", "parent text", ts)
	bodyBlock, _, ok := parentQuoteLines(parent, "100", nil)
	if !ok {
		t.Fatal("parent present must render")
	}
	if strings.Contains(bodyBlock, "· ") && strings.Contains(bodyBlock, "PM") {
		t.Fatalf("parent block must not carry a time header: %q", bodyBlock)
	}
	for _, line := range strings.Split(bodyBlock, "\n") {
		if strings.HasPrefix(line, " ") {
			t.Fatalf("body line must not lead with space: %q", line)
		}
	}
}

// TestSeenAuthorsScoping pins RevEngine round-3 #5: cached users
// NOT in SeenAuthors (e.g. DM contacts) are excluded from the
// feed roster even when they have full display info.
func TestSeenAuthorsScoping(t *testing.T) {
	conn := &TwitterConnector{}
	conn.Config.DisplaynameTemplate = "{{ .DisplayName }} (Twitter)"
	if err := conn.Config.PostProcess(); err != nil {
		t.Fatal(err)
	}
	tc := &TwitterClient{connector: conn, userCache: map[string]*types.User{
		"42": {IDStr: "42", ScreenName: "alexk", Name: "Alex Kontorovich"},
		"99": {IDStr: "99", ScreenName: "dmfriend", Name: "DM Friend"}, // cached, never seen in feed
	}}
	info := tc.feedChatInfo(&bridgev2.Portal{Portal: &database.Portal{Metadata: &PortalMetadata{Feed: &FeedPortalMetadata{Kind: "home", SeenAuthors: []string{"42"}}}}})
	for _, m := range info.Members.MemberMap {
		if string(m.Sender) == "99" {
			t.Fatal("DM-only cached user must not appear in feed roster")
		}
	}
}

// TestRecordSeenAuthorLocked pins move-to-front + cap behavior.
func TestRecordSeenAuthorLocked(t *testing.T) {
	fm := &FeedPortalMetadata{}
	recordSeenAuthorLocked(fm, "a")
	recordSeenAuthorLocked(fm, "b")
	recordSeenAuthorLocked(fm, "a") // move to front, no dup
	if len(fm.SeenAuthors) != 2 || fm.SeenAuthors[0] != "a" || fm.SeenAuthors[1] != "b" {
		t.Fatalf("seen = %v, want [a b]", fm.SeenAuthors)
	}
	for i := 0; i < seenAuthorCap+10; i++ {
		recordSeenAuthorLocked(fm, fmt.Sprintf("u%d", i))
	}
	if len(fm.SeenAuthors) != seenAuthorCap {
		t.Fatalf("seen len %d, want exactly cap %d after overflow", len(fm.SeenAuthors), seenAuthorCap)
	}
	if fm.SeenAuthors[0] != fmt.Sprintf("u%d", seenAuthorCap+9) {
		t.Fatalf("newest author must be at front, got %q", fm.SeenAuthors[0])
	}
	recordSeenAuthorLocked(fm, "")
	if len(fm.SeenAuthors) == 0 || fm.SeenAuthors[0] == "" {
		t.Fatal("empty ID must be ignored")
	}
}

// TestSeenAuthorsScopingEmpty pins #20: with no seen authors and
// no login owner, the roster is empty (not an error, never full).
func TestSeenAuthorsScopingEmpty(t *testing.T) {
	conn := &TwitterConnector{}
	conn.Config.DisplaynameTemplate = "{{ .DisplayName }} (Twitter)"
	if err := conn.Config.PostProcess(); err != nil {
		t.Fatal(err)
	}
	tc := &TwitterClient{connector: conn, userCache: map[string]*types.User{
		"42": {IDStr: "42", ScreenName: "alexk", Name: "Alex Kontorovich"},
	}}
	info := tc.feedChatInfo(&bridgev2.Portal{Portal: &database.Portal{Metadata: &PortalMetadata{Feed: &FeedPortalMetadata{Kind: "home"}}}})
	if info == nil || info.Members == nil {
		t.Fatal("members must be non-nil")
	}
	if info.Members.IsFull {
		t.Fatal("roster must stay partial")
	}
	if len(info.Members.MemberMap) != 0 {
		t.Fatalf("empty seen set must list nobody, got %d", len(info.Members.MemberMap))
	}
}
