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
	QuotedID  string // quoted tweet id, if any
	ReplyToID string

	// ConversationID is the X conversation (thread) root id. For posts
	// inside a TimelineTimelineModule it is the module's root; for
	// standalone posts it equals the post's own id.
	ConversationID string
	// InThreadModule marks posts that arrived inside a thread bundle,
	// so connector threading applies only to them (standalone posts
	// keep today's flat rendering).
	InThreadModule bool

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
	Posts      []*Post // chronological (oldest first), promoted already dropped
	TopCursor  string  // cursor above the newest entry (for gap detection/refresh)
	BottomCursor string // cursor below the oldest entry (scroll pagination)
	RawCount   int     // entries seen before filtering (diagnostics)
}

// Variables are the per-room filters ("room variables" in the design doc),
// stored in feed portal metadata and edited from the management room.
type Variables struct {
	BlockedUsers     []string `json:"blocked_users,omitempty"`     // numeric ids or @screen_name
	BlockedKeywords  []string `json:"blocked_keywords,omitempty"`  // substrings, case-insensitive
	IncludeReplies   *bool    `json:"include_replies,omitempty"`   // nil = platform default (true for X following feed)
	IncludeReposts   *bool    `json:"include_reposts,omitempty"`   // nil = true
	OnlyFollowed     *bool    `json:"only_followed,omitempty"`     // nil/false = include suggested (non-followed) authors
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
func (v *Variables) Blocked(p *Post) bool {
	if v == nil || len(v.BlockedUsers) == 0 || p == nil {
		return false
	}
	for _, entry := range v.BlockedUsers {
		e := strings.TrimSpace(strings.TrimPrefix(entry, "@"))
		if e == "" {
			continue
		}
		if e == p.AuthorID {
			return true
		}
		if p.Author != nil && strings.EqualFold(e, p.Author.ScreenName) {
			return true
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
			lower := strings.ToLower(p.Text)
			blocked := false
			for _, kw := range v.BlockedKeywords {
				if kw != "" && strings.Contains(lower, strings.ToLower(kw)) {
					blocked = true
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
		return posts[i].CreatedAt.Before(posts[j].CreatedAt)
	})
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
	return msg
}

func mediaAttachments(p *Post) []*types.Attachment {
	out := make([]*types.Attachment, 0, len(p.Media))
	for _, m := range p.Media {
		if m == nil {
			continue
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

// PermalinkFor builds the canonical post URL.
func PermalinkFor(screenName, tweetID string) string {
	if screenName == "" {
		screenName = "i"
	}
	return fmt.Sprintf("https://x.com/%s/status/%s", screenName, tweetID)
}
