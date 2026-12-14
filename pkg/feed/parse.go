// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package feed

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

// tweetDateLayout is X's legacy `created_at` format in GraphQL tweet results.
const tweetDateLayout = "Mon Jan 02 15:04:05 -0700 2006"

// ParseTimelinePage parses a raw HomeLatestTimeline response body.
//
// Promoted entries are dropped here (hard no-ads invariant) and never
// returned. Returned posts are sorted oldest-first.
func ParseTimelinePage(body []byte) (*Page, error) {
	if !json.Valid(body) {
		return nil, fmt.Errorf("invalid JSON in timeline response")
	}
	// Surface GraphQL-level errors instead of returning an empty page.
	if errs := gjson.GetBytes(body, "errors"); errs.Exists() && errs.IsArray() && len(errs.Array()) > 0 {
		return nil, fmt.Errorf("timeline GraphQL errors: %s", errs.Raw)
	}
	entries := gjson.GetBytes(body, "data.home.home_timeline_urt.instructions")
	if !entries.Exists() {
		return nil, fmt.Errorf("timeline response missing data.home.home_timeline_urt.instructions")
	}
	page := &Page{}
	for _, ins := range entries.Array() {
		typ := ins.Get("type").String()
		switch typ {
		case "TimelineAddEntries":
			for _, entry := range ins.Get("entries").Array() {
				page.RawCount++
				parseEntry(entry, page)
			}
		case "TimelineReplaceEntry":
			// Cursor replacement entries (refresh mode) — capture cursors.
			parseEntry(ins.Get("entry"), page)
		}
	}
	SortByTime(page.Posts)
	return page, nil
}

func parseEntry(entry gjson.Result, page *Page) {
	if !entry.Exists() {
		return
	}
	entryID := entry.Get("entryId").String()
	content := entry.Get("content")
	switch {
	case strings.HasPrefix(entryID, "cursor-bottom"):
		page.BottomCursor = content.Get("value").String()
		return
	case strings.HasPrefix(entryID, "cursor-top"):
		page.TopCursor = content.Get("value").String()
		return
	}
	if content.Get("entryType").String() == "TimelineTimelineModule" {
		parseThreadModule(entryID, content, page)
		return
	}
	if content.Get("entryType").String() != "TimelineTimelineItem" {
		return
	}
	itemContent := content.Get("itemContent")
	if itemContent.Get("itemType").String() != "TimelineTweet" {
		return
	}
	if itemContent.Get("tweetDisplayType").String() == "Promoted" || strings.Contains(entryID, "promoted") || itemContent.Get("promotedMetadata").Exists() {
		return // no ads, ever
	}
	post := parseTweetResult(itemContent.Get("tweet_results.result"))
	if post != nil {
		page.Posts = append(page.Posts, post)
	}
}

// parseThreadModule handles a TimelineTimelineModule entry: X's bundled
// thread/conversation. Items are ordered oldest-first (root first) and
// linked via in_reply_to. Promoted items are dropped; a module whose
// entryId marks it promoted is dropped whole. Each surviving post gets
// ConversationID (the module root) and InThreadModule set.
func parseThreadModule(entryID string, content gjson.Result, page *Page) {
	if strings.Contains(entryID, "promoted") {
		return // no ads, ever
	}
	items := content.Get("items")
	if !items.Exists() {
		return
	}
	var posts []*Post
	for _, item := range items.Array() {
		ic := item.Get("item.itemContent")
		if !ic.Exists() || ic.Get("itemType").String() != "TimelineTweet" {
			continue
		}
		if ic.Get("tweetDisplayType").String() == "Promoted" || ic.Get("promotedMetadata").Exists() {
			continue
		}
		p := parseTweetResult(ic.Get("tweet_results.result"))
		if p != nil {
			posts = append(posts, p)
		}
	}
	if len(posts) == 0 {
		return
	}
	// Module root: walked from the items' own reply links — the
	// post no other item replies to. The entryId suffix
	// ("home-conversation-<id>") is NOT the root: live payloads show
	// it carrying the newest post's ID, which threaded replies
	// under their own child. Fall back to the first item's
	// conversation id, then the first post id, then the suffix.
	rootID := moduleRootID(posts)
	if rootID == "" {
		rootID = posts[0].ConversationID
	}
	if rootID == "" {
		rootID = posts[0].ID
	}
	if rootID == "" {
		if idx := strings.LastIndex(entryID, "-"); idx >= 0 {
			rootID = entryID[idx+1:]
		}
	}
	for _, p := range posts {
		p.ConversationID = rootID
		p.InThreadModule = true
		page.Posts = append(page.Posts, p)
	}
}

// moduleRootID walks the in_reply_to links inside a thread module
// and returns the root post: the item that replies to nothing in
// the module (its ReplyToID is empty or points outside the bundle).
// Empty when every item replies to another item in the module (a
// cycle or a truncated bundle whose head is missing).
func moduleRootID(posts []*Post) string {
	ids := make(map[string]bool, len(posts))
	for _, p := range posts {
		ids[p.ID] = true
	}
	for _, p := range posts {
		if p.ReplyToID == "" || !ids[p.ReplyToID] {
			return p.ID
		}
	}
	return ""
}

// parseTweetResult converts a tweet_results.result GraphQL node into a Post.
// noteMediaIndices returns the note entity_set indices for the
// media item with the same ID, or nil when absent.
func noteMediaIndices(noteEnt gjson.Result, media *types.AttachmentInfo) []int {
	if media == nil || !noteEnt.Exists() {
		return nil
	}
	if ent := parseEntities(noteEnt); ent != nil {
		for i := range ent.Media {
			if ent.Media[i].IDStr == media.IDStr && len(ent.Media[i].Indices) >= 2 {
				return ent.Media[i].Indices
			}
		}
	}
	return nil
}

func parseTweetResult(res gjson.Result) *Post {
	if !res.Exists() {
		return nil
	}
	// TweetWithVisibilityResults wraps the real tweet under `tweet`
	// (e.g. followers-only posts). Unwrap before any field reads;
	// a tombstone inside the wrapper is still rejected below.
	if res.Get("__typename").String() == "TweetWithVisibilityResults" {
		if inner := res.Get("tweet"); inner.Exists() {
			res = inner
		}
	}
	if res.Get("__typename").String() == "TweetTombstone" {
		return nil
	}
	legacy := res.Get("legacy")
	if !legacy.Exists() {
		return nil
	}
	idStr := legacy.Get("id_str").String()
	if idStr == "" {
		idStr = res.Get("rest_id").String()
	}
	if idStr == "" {
		return nil
	}
	author := parseUser(res.Get("core.user_results.result"))
	var authorID, screenName string
	if author != nil {
		authorID = author.IDStr
		screenName = author.ScreenName
	}
	if authorID == "" {
		authorID = legacy.Get("user_id_str").String()
	}

	post := &Post{
		ID:             idStr,
		AuthorID:       authorID,
		Author:         author,
		Text:           legacy.Get("full_text").String(),
		Permalink:      PermalinkFor(screenName, idStr),
		ConversationID: legacy.Get("conversation_id_str").String(),
	}
	// Long-form (note) tweets: legacy full_text is a truncated preview.
	// The complete text is in note_tweet_results.result.text with its
	// matching entities in entity_set.
	noteResult := res.Get("note_tweet.note_tweet_results.result")
	noteText := noteResult.Get("text").String()
	usingNoteText := noteText != ""
	if usingNoteText {
		post.Text = noteText
	}
	noteEnt := noteResult.Get("entity_set")
	useNoteEnt := noteEnt.Exists() && noteEnt.IsObject()
	// Legacy entities index the truncated preview. When the note
	// text replaces it, only note entities may be attached; with
	// no entity_set there are none (media recovery below still
	// salvages the attachment list with indices cleared).
	if !usingNoteText || useNoteEnt {
		entSrc := legacy.Get("entities")
		if useNoteEnt {
			entSrc = noteEnt
		}
		if ent := parseEntities(entSrc); ent != nil {
			post.Entities = ent
			post.Media = make([]*types.AttachmentInfo, 0, len(ent.Media))
			for i := range ent.Media {
				post.Media = append(post.Media, &ent.Media[i])
			}
		}
	}
	// A note entity_set that omits media must not discard legacy media:
	// attachments live in legacy entities when the note set has none.
	// Legacy/extended indices point into the preview full_text, which
	// the note text replaced: carrying them over would let the
	// converter delete prose ranges from the note caption. Clear them
	// whenever the displayed text is the note text (not the preview).
	// This also covers note-without-entity_set: entities stay nil,
	// but the attachment list is salvaged with indices cleared.
	if usingNoteText && len(post.Media) == 0 {
		if legacyEnt := parseEntities(legacy.Get("entities")); legacyEnt != nil && len(legacyEnt.Media) > 0 {
			post.Media = make([]*types.AttachmentInfo, 0, len(legacyEnt.Media))
			for i := range legacyEnt.Media {
				legacyEnt.Media[i].Indices = nil
				post.Media = append(post.Media, &legacyEnt.Media[i])
			}
		}
	}
	// Extended entities carry the FULL attachment list (multi-photo,
	// video); legacy entities.media may hold only one preview item.
	// Prefer extended whenever it exists, over whichever source won
	// above (including the note-fallback path).
	if ext := parseEntities(legacy.Get("extended_entities")); ext != nil && len(ext.Media) > 0 {
		post.Media = make([]*types.AttachmentInfo, 0, len(ext.Media))
		for i := range ext.Media {
			if usingNoteText {
				// Extended indices point into the preview text.
				// Adopt the note entity_set indices for the same
				// media item (note coordinates) when present, so
				// the converter removes the t.co link; else clear.
				ext.Media[i].Indices = noteMediaIndices(noteEnt, &ext.Media[i])
			}
			post.Media = append(post.Media, &ext.Media[i])
		}
	}
	// Media from the note entity_set keeps its indices: they point
	// into the note text and locate the attachment link the
	// converter removes. Legacy/extended paths cleared theirs
	// above (preview coordinates). usingNoteText drove that choice;
	// it has no remaining use here.
	if rp := res.Get("core.user_results.result.relationship_perspectives.following"); rp.Exists() && rp.Type == gjson.True {
		following := true
		post.AuthorFollowing = &following
	} else if rp.Exists() && rp.Type == gjson.False {
		following := false
		post.AuthorFollowing = &following
	}
	if fav := legacy.Get("favorited"); fav.Exists() && (fav.Type == gjson.True || fav.Type == gjson.False) {
		liked := fav.Bool()
		post.ViewerLiked = &liked
	}
	if ts, err := time.Parse(tweetDateLayout, legacy.Get("created_at").String()); err == nil {
		post.CreatedAt = ts
	}
	if legacy.Get("in_reply_to_status_id_str").String() != "" {
		post.IsReply = true
		post.ReplyToID = legacy.Get("in_reply_to_status_id_str").String()
	}
	if quoted := res.Get("quoted_status_result.result"); quoted.Exists() {
		if q := parseTweetResult(quoted); q != nil {
			post.QuotedID = q.ID
			post.Quoted = q
		}
	}
	// Retweet unwrapping: legacy.retweeted_status_result holds the original.
	if rt := legacy.Get("retweeted_status_result"); rt.Exists() && rt.IsObject() {
		// A repost whose original cannot be parsed (tombstone/deleted)
		// must be rejected outright: degrading it to a preview post
		// would slip past include_reposts=false and display the RT
		// preview text as if it were the content.
		if !rt.Get("result").Exists() {
			return nil
		}
		orig := parseTweetResult(rt.Get("result"))
		if orig == nil {
			return nil
		}
		post.IsRepost = true
		post.RepostOf = orig
		// The repost's own timestamp/author describe the share; the
		// original's describe the content. Feed ordering uses the
		// share time (when it entered the home timeline).
		post.Promoted = false
	}
	return post
}

func parseUser(res gjson.Result) *types.User {
	if !res.Exists() {
		return nil
	}
	// Timeline user results carry a legacy sub-object with REST-shaped fields.
	legacy := res.Get("legacy")
	if !legacy.Exists() {
		legacy = res
	}
	u := &types.User{
		IDStr:                legacy.Get("id_str").String(),
		Name:                 legacy.Get("name").String(),
		ScreenName:           legacy.Get("screen_name").String(),
		ProfileImageURL:      legacy.Get("profile_image_url_https").String(),
		ProfileImageURLHTTPS: legacy.Get("profile_image_url_https").String(),
		Description:          legacy.Get("description").String(),
		Protected:            legacy.Get("protected").Bool(),
		Verified:             legacy.Get("verified").Bool(),
		FollowersCount:       int(legacy.Get("followers_count").Int()),
		FriendsCount:         int(legacy.Get("friends_count").Int()),
		CreatedAt:            legacy.Get("created_at").String(),
	}
	if u.IDStr == "" {
		u.IDStr = res.Get("rest_id").String()
	}
	if id, err := strconv.ParseInt(u.IDStr, 10, 64); err == nil {
		u.ID = id
	}
	if u.ProfileImageURL == "" {
		u.ProfileImageURL = legacy.Get("profile_image_url").String()
	}
	return u
}

func parseEntities(ent gjson.Result) *types.Entities {
	if !ent.Exists() {
		return nil
	}
	out := &types.Entities{}
	for _, m := range ent.Get("user_mentions").Array() {
		um := types.UserMention{
			ID:         m.Get("id").Int(),
			IDStr:      m.Get("id_str").String(),
			Name:       m.Get("name").String(),
			ScreenName: m.Get("screen_name").String(),
		}
		if idx := m.Get("indices"); idx.Exists() && len(idx.Array()) == 2 {
			um.Indices = []int{int(idx.Array()[0].Int()), int(idx.Array()[1].Int())}
		}
		out.UserMentions = append(out.UserMentions, um)
	}
	for _, u := range ent.Get("urls").Array() {
		item := types.URLs{
			URL:         u.Get("url").String(),
			ExpandedURL: u.Get("expanded_url").String(),
			DisplayURL:  u.Get("display_url").String(),
		}
		if idx := u.Get("indices"); idx.Exists() && len(idx.Array()) == 2 {
			item.Indices = []int{int(idx.Array()[0].Int()), int(idx.Array()[1].Int())}
		}
		out.URLs = append(out.URLs, item)
	}
	for _, m := range ent.Get("media").Array() {
		ai := types.AttachmentInfo{
			ID:            m.Get("id").Int(),
			IDStr:         m.Get("id_str").String(),
			MediaURL:      m.Get("media_url_https").String(),
			MediaURLHTTPS: m.Get("media_url_https").String(),
			URL:           m.Get("url").String(),
			DisplayURL:    m.Get("display_url").String(),
			ExpandedURL:   m.Get("expanded_url").String(),
			Type:          m.Get("type").String(),
		}
		if idx := m.Get("indices"); idx.Exists() && len(idx.Array()) == 2 {
			ai.Indices = []int{int(idx.Array()[0].Int()), int(idx.Array()[1].Int())}
		}
		if sizes := m.Get("sizes"); sizes.Exists() {
			getSize := func(key string) types.ImageSize {
				s := sizes.Get(key)
				return types.ImageSize{W: int(s.Get("w").Int()), H: int(s.Get("h").Int()), Resize: s.Get("resize").String()}
			}
			ai.Sizes = types.Sizes{
				Thumb:  getSize("thumb"),
				Small:  getSize("small"),
				Large:  getSize("large"),
				Medium: getSize("medium"),
			}
		}
		if orig := m.Get("original_info"); orig.Exists() {
			ai.OriginalInfo = types.OriginalInfo{
				URL:    orig.Get("url").String(),
				Width:  int(orig.Get("width").Int()),
				Height: int(orig.Get("height").Int()),
			}
		}
		if vi := m.Get("video_info"); vi.Exists() {
			ai.VideoInfo.AspectRatio = intsFromResult(vi.Get("aspect_ratio"))
			ai.VideoInfo.DurationMillis = int(vi.Get("duration_millis").Int())
			for _, v := range vi.Get("variants").Array() {
				ai.VideoInfo.Variants = append(ai.VideoInfo.Variants, types.Variant{
					Bitrate:     int(v.Get("bitrate").Int()),
					ContentType: v.Get("content_type").String(),
					URL:         v.Get("url").String(),
				})
			}
		}
		out.Media = append(out.Media, ai)
	}
	return out
}

func intsFromResult(r gjson.Result) []int {
	if !r.Exists() {
		return nil
	}
	arr := r.Array()
	out := make([]int, 0, len(arr))
	for _, v := range arr {
		out = append(out, int(v.Int()))
	}
	return out
}

// AuthorIDsNeedingResolution returns every author ID referenced by
// posts (outer, repost-original, quoted) whose embedded record is
// missing or lacks a screen name — the poller backfills these via
// GetUsersByIdsForXChat before conversion so headers never render
// raw numeric UIDs.
func AuthorIDsNeedingResolution(posts []*Post) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(id string, u *types.User) {
		if id == "" {
			return
		}
		// Handle-only records also need warming: the cache merge
		// (cached name beats handle-only) only helps if the cache
		// actually holds a fuller record for this author.
		if u != nil && u.ScreenName != "" && u.Name != "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	for _, p := range posts {
		if p == nil {
			continue
		}
		add(p.AuthorID, p.Author)
		if p.RepostOf != nil {
			add(p.RepostOf.AuthorID, p.RepostOf.Author)
		}
		if p.Quoted != nil {
			add(p.Quoted.AuthorID, p.Quoted.Author)
		}
	}
	return out
}

// AuthorUsers returns the distinct authors in a page (for ghost caching).
func AuthorUsers(posts []*Post) map[string]*types.User {
	out := make(map[string]*types.User)
	for _, p := range posts {
		if p != nil && p.Author != nil && p.AuthorID != "" {
			out[p.AuthorID] = p.Author
		}
		if p != nil && p.RepostOf != nil && p.RepostOf.Author != nil && p.RepostOf.AuthorID != "" {
			out[p.RepostOf.AuthorID] = p.RepostOf.Author
		}
		if p != nil && p.Quoted != nil && p.Quoted.Author != nil && p.Quoted.AuthorID != "" {
			out[p.Quoted.AuthorID] = p.Quoted.Author
		}
	}
	return out
}
