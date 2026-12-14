// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Package feed implements chronological home-timeline mirroring for the X
// bridge. It is intentionally isolated from the DM connector: the connector
// only provides a session-backed timeline fetcher, ghost resolution, and
// portal delivery hooks, so upstream rebases stay near-zero-conflict.
//
// Invariants enforced here:
//   - Chronological order only (batches are re-sorted by post timestamp).
//   - No ads/promoted posts, ever (hard filter, not configurable).
//   - Room variables (blocked users etc.) apply to poll, catch-up and
//     scroll backfill alike.
package feed

import (
	"fmt"
	"html"
	"sort"
	"strings"
	"time"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

// Post is a normalised timeline post, independent of wire format.
type Post struct {
	ID        string // tweet rest id
	AuthorID  string // numeric user id (ghost id)
	Author    *types.User
	Text      string
	Entities  *types.Entities
	CreatedAt time.Time
	Permalink string

	IsReply   bool
	IsRepost  bool
	RepostOf  *Post // set when IsRepost: the original post (author may differ)
	Promoted  bool  // hard-filtered before delivery
	Media     []*types.AttachmentInfo
	// OverflowLinks holds direct video URLs for attachments that
	// exceeded the mirror size cap (original quality, not mirrored).
	// The connector renders them with size + reason lines.
	OverflowLinks []OverflowLink
	QuotedID  string // quoted tweet id, if any
	Quoted    *Post  // parsed quoted post, if any (rendered inline)
	ReplyToID string

	// ConversationID is the X conversation (thread) root id. For posts
	// inside a TimelineTimelineModule it is the module's root; for
	// standalone posts it equals the post's own id.
	ConversationID string
	// InThreadModule marks posts that arrived inside a thread bundle,
	// so connector threading applies only to them (standalone posts
	// keep today's flat rendering).
	InThreadModule bool

	// ViewerLiked is the authenticated login's own like state for this
	// tweet, from legacy.favorited. nil = flag absent (unknown). Used to
	// mirror X-side like/unlike back into the feed room.
	ViewerLiked *bool

	// AuthorFollowing is whether the login follows the effective author,
	// from relationship_perspectives.following in the GraphQL payload.
	// nil = unknown (flag absent); posts with unknown authors are kept
	// when OnlyFollowed filtering is on.
	AuthorFollowing *bool
}

// TweetID is the bridge message ID for a post.
func (p *Post) TweetID() string { return p.ID }

// Page is one parsed timeline page.
type Page struct {
	Posts        []*Post // chronological (oldest first), promoted already dropped
	TopCursor    string  // cursor above the newest entry (for gap detection/refresh)
	BottomCursor string  // cursor below the oldest entry (scroll pagination)
	RawCount     int     // entries seen before filtering (diagnostics)
}

// Variables are the per-room filters ("room variables" in the design doc),
// stored in feed portal metadata and edited from the management room.
type Variables struct {
	BlockedUsers     []string `json:"blocked_users,omitempty"`      // numeric ids or @screen_name
	BlockedKeywords  []string `json:"blocked_keywords,omitempty"`   // substrings, case-insensitive
	IncludeReplies   *bool    `json:"include_replies,omitempty"`    // nil = platform default (true for X following feed)
	IncludeReposts   *bool    `json:"include_reposts,omitempty"`    // nil = true
	OnlyFollowed     *bool    `json:"only_followed,omitempty"`      // nil/false = include suggested (non-followed) authors
	PollIntervalSecs int      `json:"poll_interval_secs,omitempty"` // 0 = connector default
}

func (v *Variables) includeReplies() bool {
	if v == nil || v.IncludeReplies == nil {
		return true
	}
	return *v.IncludeReplies
}

func (v *Variables) includeReposts() bool {
	if v == nil || v.IncludeReposts == nil {
		return true
	}
	return *v.IncludeReposts
}

func (v *Variables) onlyFollowed() bool {
	return v != nil && v.OnlyFollowed != nil && *v.OnlyFollowed
}

// EffectiveAuthor is the post whose author/text the room shows (the
// original for reposts).
func (p *Post) EffectiveAuthor() *Post {
	if p.IsRepost && p.RepostOf != nil {
		return p.RepostOf
	}
	return p
}

// Blocked reports whether the post's author matches a blocked user entry.
// For reposts both the reposter and the original author are checked: the
// room displays the original's content, so blocking the original author
// must drop their reposts too.
func (v *Variables) Blocked(p *Post) bool {
	if v == nil || len(v.BlockedUsers) == 0 || p == nil {
		return false
	}
	for _, candidate := range []*Post{p, p.EffectiveAuthor()} {
		for _, entry := range v.BlockedUsers {
			e := strings.TrimSpace(strings.TrimPrefix(entry, "@"))
			if e == "" {
				continue
			}
			if e == candidate.AuthorID {
				return true
			}
			if candidate.Author != nil && strings.EqualFold(e, candidate.Author.ScreenName) {
				return true
			}
		}
	}
	return false
}

// Filter applies room variables plus reply/repost toggles. Promoted posts
// are dropped by the parser and never reach here, but double-check.
// The input slice is not mutated.
func (v *Variables) Filter(posts []*Post) []*Post {
	out := make([]*Post, 0, len(posts))
	for _, p := range posts {
		if p == nil || p.Promoted {
			continue
		}
		if v.Blocked(p) {
			continue
		}
		if p.IsReply && !v.includeReplies() {
			continue
		}
		if p.IsRepost && !v.includeReposts() {
			continue
		}
		if v.onlyFollowed() {
			// Suggested = effective author not followed. Unknown flags
			// (flag absent in payload) are kept rather than dropped.
			if f := p.EffectiveAuthor().AuthorFollowing; f != nil && !*f {
				continue
			}
		}
		if v != nil && len(v.BlockedKeywords) > 0 {
			// Check both the outer text (existing behavior) and the
			// displayed original text for reposts: conversion shows the
			// original, whose full text may not appear in the RT preview.
			texts := []string{p.Text}
			if p.IsRepost && p.RepostOf != nil && p.RepostOf.Text != p.Text {
				texts = append(texts, p.RepostOf.Text)
			}
			blocked := false
			for _, text := range texts {
				// X escapes &, <, > in full_text; match the text users
				// see. Stored Text stays raw (conversion decodes it).
				lower := strings.ToLower(html.UnescapeString(text))
				for _, kw := range v.BlockedKeywords {
					if kw != "" && strings.Contains(lower, strings.ToLower(kw)) {
						blocked = true
						break
					}
				}
				if blocked {
					break
				}
			}
			if blocked {
				continue
			}
		}
		out = append(out, p)
	}
	return out
}

// SortByTime sorts posts oldest-first (required by FetchMessagesResponse).
func SortByTime(posts []*Post) {
	sort.SliceStable(posts, func(i, j int) bool {
		if !posts[i].CreatedAt.Equal(posts[j].CreatedAt) {
			return posts[i].CreatedAt.Before(posts[j].CreatedAt)
		}
		// Equal timestamps (same-second posts): ascending tweet ID
		// keeps delivery order consistent with the ID watermark, so
		// a same-second batch can't strand its lower IDs behind it.
		return compareSnowflakeIDs(posts[i].ID, posts[j].ID) < 0
	})
}

// compareSnowflakeIDs orders numeric tweet IDs by (length, lex),
// which equals numeric order for same-era decimal IDs.
func compareSnowflakeIDs(a, b string) int {
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// DedupAfter removes posts at-or-before the anchor id (by tweet id set),
// used for forward catch-up where the API page overlaps already-bridged posts.
// The input slice is not mutated.
func DedupAfter(posts []*Post, seen map[string]bool) []*Post {
	if len(seen) == 0 {
		return posts
	}
	out := make([]*Post, 0, len(posts))
	for _, p := range posts {
		if p != nil && !seen[p.ID] {
			out = append(out, p)
		}
	}
	return out
}

// ToMessageData maps a post onto the connector's existing conversion input,
// so media re-hosting, formatting and mentions reuse the DM path unchanged.
func (p *Post) ToMessageData() *types.MessageData {
	effective := p
	if p.IsRepost && p.RepostOf != nil {
		effective = p.RepostOf
	}
	msg := &types.MessageData{
		ID:       p.ID,
		SenderID: effective.AuthorID,
		Text:     effective.Text,
		Entities: effective.Entities,
		Time:     effective.CreatedAt.Format(time.RFC3339),
	}
	if p.IsRepost {
		msg.Forwarded = true
		o := p.RepostOf
		msg.ForwardedText = o.Text
		msg.ForwardedEntities = o.Entities
		if len(o.Media) > 0 {
			msg.Attachments = mediaAttachments(o)
		}
	} else if len(effective.Media) > 0 {
		msg.Attachments = mediaAttachments(effective)
	}
	if effective.ReplyToID != "" && !p.IsRepost {
		msg.ReplyData.ID = effective.ReplyToID
	}
	// Quoted original media rides along as extra attachments; the
	// connector renders quote text inline and appends these parts
	// after the quote block (see convertFeedPostInBatch).
	if q := p.QuotedPost(); q != nil {
		msg.Attachments = append(msg.Attachments, quotedMediaAttachments(q.EffectiveAuthor())...)
	}
	return msg
}

// QuotedPost returns the parsed quoted post (the outer post's own
// quote, or the repost-original's quote for reposts of quotes).
func (p *Post) QuotedPost() *Post {
	if p == nil {
		return nil
	}
	if p.Quoted != nil {
		return p.Quoted
	}
	if p.IsRepost && p.RepostOf != nil {
		return p.RepostOf.Quoted
	}
	return nil
}

func mediaAttachments(p *Post) []*types.Attachment {
	out := make([]*types.Attachment, 0, len(p.Media))
	if p != nil {
		p.OverflowLinks = nil
	}
	for _, m := range p.Media {
		if m == nil {
			continue
		}
		if m.Type == "video" || m.Type == "animated_gif" {
			// Mirror the highest-quality variant that fits the
			// homeserver upload cap. If the best variant is
			// oversize, skip the upload (never downgrade the
			// mirrored copy); the connector adds a direct-link
			// line with the reason instead.
			if best, ok := highestFitVariant(m); ok {
				cp := *m
				cp.VideoInfo.Variants = []types.Variant{best}
				m = &cp
			} else {
				if p != nil {
					if link := collectOverflow(m); link != nil {
						p.OverflowLinks = append(p.OverflowLinks, *link)
					}
				}
				continue
			}
		}
		att := &types.Attachment{}
		switch m.Type {
		case "photo":
			att.Photo = m
		case "video":
			att.Video = m
		case "animated_gif":
			att.AnimatedGif = m
		default:
			// Tweet entities use media type values photo/video/animated_gif;
			// anything else goes through the legacy Media field.
			att.Media = m
		}
		out = append(out, att)
	}
	return out
}

// quotedMediaAttachments maps a quoted post's media onto attachments
// with cloned AttachmentInfos and cleared Indices: the indices point
// into the QUOTED text, and the shared converter would otherwise
// apply them to the outer post's text and cut the wrong span.
func quotedMediaAttachments(p *Post) []*types.Attachment {
	if p == nil {
		return nil
	}
	out := make([]*types.Attachment, 0, len(p.Media))
	for _, m := range p.Media {
		if m == nil {
			continue
		}
		cp := *m
		cp.Indices = nil
		if cp.Type == "video" || cp.Type == "animated_gif" {
			if best, ok := highestFitVariant(&cp); ok {
				cp.VideoInfo.Variants = []types.Variant{best}
			} else {
				if link := collectOverflow(&cp); link != nil {
					p.OverflowLinks = append(p.OverflowLinks, *link)
				}
				continue
			}
		}
		att := &types.Attachment{}
		switch cp.Type {
		case "photo":
			att.Photo = &cp
		case "video":
			att.Video = &cp
		case "animated_gif":
			att.AnimatedGif = &cp
		default:
			att.Media = &cp
		}
		out = append(out, att)
	}
	return out
}

// PermalinkFor builds the canonical post URL.
func PermalinkFor(screenName, tweetID string) string {
	if screenName == "" {
		screenName = "i"
	}
	return fmt.Sprintf("https://x.com/%s/status/%s", screenName, tweetID)
}
