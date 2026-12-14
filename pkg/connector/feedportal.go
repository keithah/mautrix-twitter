// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Feed portal integration for the X connector.
//
// Feed portals live in their own portal-key namespace (`feed/home`,
// `feed/author/<userID>`) so they never collide with DM conversation IDs.
// All feed logic lives in pkg/feed; this file only translates between
// bridgev2 portals/events and that package.
package connector

import (
	"context"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/util/ptr"

	"go.mau.fi/mautrix-twitter/pkg/feed"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

const (
	feedPortalPrefixHome   = "feed/home"
	feedPortalPrefixForYou = "feed/foryou"
	feedPortalPrefixAuthor = "feed/author/"
)

// IsFeedPortalID reports whether a portal ID belongs to the feed namespace.
func IsFeedPortalID(id networkid.PortalID) bool {
	s := string(id)
	return s == feedPortalPrefixHome || s == feedPortalPrefixForYou || strings.HasPrefix(s, feedPortalPrefixAuthor)
}

// feedKindOfPortal maps a feed portal ID to its Kind string, and reports
// whether the portal is one of the two timeline-mirror rooms (followers
// or for-you) where top-level posting is allowed.
func feedKindOfPortal(portalID string) (kind string, mirror bool) {
	switch {
	case portalID == feedPortalPrefixHome:
		return "home", true
	case portalID == feedPortalPrefixForYou:
		return "foryou", true
	case strings.HasPrefix(portalID, feedPortalPrefixAuthor):
		return "author", false
	default:
		return "", false
	}
}

// feedMessageID returns the network message ID for a post in a feed portal.
// bridgev2 dedups by (receiver, message ID) only, so the home room and a
// breakout room would collide on the bare tweet ID and drop whichever copy
// arrived second. Home (chronological followers) keeps the bare tweet ID
// (already-bridged history); foryou, breakouts, and any other portal are
// scoped by portal ID so a post can exist in multiple feed rooms. Thread
// roots and reply targets use feedThreadRootID/feedReplyID, which resolve
// through the same scoping.
func feedMessageID(portalID string, tweetID string) networkid.MessageID {
	// Bare ID for the home portal (and unknown/empty, e.g. DM paths that
	// never call this): already-bridged home history keeps its IDs.
	if portalID == "" || portalID == feedPortalPrefixHome {
		return networkid.MessageID(tweetID)
	}
	return networkid.MessageID(portalID + "/" + tweetID)
}

// threadRootResolvable reports whether a conversation root tweet will
// exist as a message in this portal: only when it is already stored
// here or part of the current conversion batch (home included: home's
// filter can drop a root while keeping its module reply, and threading
// under a phantom root must not happen there either).
func (tc *TwitterClient) threadRootResolvable(ctx context.Context, portal *bridgev2.Portal, rootID string, batch map[string]networkid.MessageID) bool {
	// Home included: a bare-ID root only resolves if the room actually
	// contains it (stored or in this batch). Home's filter can drop a
	// root while keeping its module reply; threading under a phantom
	// root must not happen there either.
	if batch != nil {
		if _, ok := batch[rootID]; ok {
			return true
		}
	}
	local := feedMessageID(string(portal.PortalKey.ID), rootID)
	msg, err := tc.connector.br.DB.Message.GetFirstPartByID(ctx, portal.Receiver, local)
	return err == nil && msg != nil
}

// threadRootResolvable is the pure core used by tests: a root
// resolves only via batch or stored presence.
func threadRootResolvable(portalID, rootID string, batch map[string]bool, stored bool) bool {
	_ = portalID
	if batch != nil && batch[rootID] {
		return true
	}
	return stored
}

func feedThreadRootID(portalID, rootID, _ string) networkid.MessageID {
	return feedMessageID(portalID, rootID)
}

// feedReplyID resolves a reply target tweet ID to its message ID in this
// portal. A reply target usually lives in the same portal (the thread
// bundle was delivered together), so the portal-scoped ID is right. But a
// breakout reply can target a post that was never delivered to that
// breakout (e.g. it replies to someone else's post): then only the home
// copy (bare tweet ID) exists, and pointing at the scoped ID would dangle.
func (tc *TwitterClient) feedReplyID(ctx context.Context, portal *bridgev2.Portal, replyToID string) networkid.MessageID {
	return tc.feedReplyIDInBatch(ctx, portal, replyToID, nil)
}

// feedReplyIDInBatch resolves a reply target, consulting the current
// backfill batch first: a parent converted in the same batch is not in
// the DB yet, so the DB-only lookup would fall back to the bare tweet
// ID and store a dangling reply target (the parent row carries the
// scoped ID). Batch members win; stored rows next; home bare ID last.
func (tc *TwitterClient) feedReplyIDInBatch(ctx context.Context, portal *bridgev2.Portal, replyToID string, batch map[string]networkid.MessageID) networkid.MessageID {
	if id, ok := batch[replyToID]; ok {
		return id
	}
	local := feedMessageID(string(portal.PortalKey.ID), replyToID)
	if string(portal.PortalKey.ID) == feedPortalPrefixHome {
		return local
	}
	// For-you replies target posts delivered to the for-you room
	// (scoped IDs); a parent only in the followers room is quoted
	// inline instead (resolveReplyID handles the dangling case).
	// Receiver is shared across feed portals of this login, so a DB hit
	// for the scoped ID means the target really is in this portal.
	if msg, err := tc.connector.br.DB.Message.GetFirstPartByID(ctx, portal.Receiver, local); err == nil && msg != nil {
		return local
	}
	return networkid.MessageID(replyToID)
}

// feedMessageIDsForBatch indexes a batch's posts by bare tweet ID to
// their per-portal message IDs (used for in-batch reply resolution).
func feedMessageIDsForBatch(portalID string, posts []*feed.Post) map[string]networkid.MessageID {
	out := make(map[string]networkid.MessageID, len(posts))
	for _, p := range posts {
		if p != nil {
			out[p.ID] = feedMessageID(portalID, p.ID)
		}
	}
	return out
}

// resolveReplyID is the pure core of feedReplyIDInBatch (no DB):
// batch hit > scoped local ID > home bare ID. stored reports whether
// the scoped ID already exists in this portal.
func resolveReplyID(portalID, replyToID string, batch map[string]networkid.MessageID, stored bool) networkid.MessageID {
	if id, ok := batch[replyToID]; ok {
		return id
	}
	if portalID == feedPortalPrefixHome || stored {
		return feedMessageID(portalID, replyToID)
	}
	return networkid.MessageID(replyToID)
}

// bareTweetID strips a feed portal scope prefix from a stored message
// ID, returning the underlying tweet ID (identity for bare home IDs).
func bareTweetID(id string) string {
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return id[i+1:]
	}
	return id
}

func (tc *TwitterClient) feedHomePortalKey() networkid.PortalKey {
	return networkid.PortalKey{
		ID:       networkid.PortalID(feedPortalPrefixHome),
		Receiver: tc.userLogin.ID,
	}
}

func (tc *TwitterClient) feedForYouPortalKey() networkid.PortalKey {
	return networkid.PortalKey{
		ID:       networkid.PortalID(feedPortalPrefixForYou),
		Receiver: tc.userLogin.ID,
	}
}

func (tc *TwitterClient) feedAuthorPortalKey(authorID string) networkid.PortalKey {
	return networkid.PortalKey{
		ID:       networkid.PortalID(feedPortalPrefixAuthor + authorID),
		Receiver: tc.userLogin.ID,
	}
}

func feedMetaOf(portal *bridgev2.Portal) *FeedPortalMetadata {
	if portal == nil {
		return nil
	}
	meta, _ := portal.Metadata.(*PortalMetadata)
	if meta == nil {
		return nil
	}
	return meta.Feed
}

// ensureFeedMeta initialises feed metadata on a portal (home or breakout),
// creating the portal row via GetPortalByKey when needed.
func (tc *TwitterClient) ensureFeedPortal(ctx context.Context, key networkid.PortalKey, kind, authorID string) (*bridgev2.Portal, error) {
	portal, err := tc.connector.br.GetPortalByKey(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("get/create feed portal: %w", err)
	}
	meta, _ := portal.Metadata.(*PortalMetadata)
	if meta == nil {
		return nil, fmt.Errorf("feed portal has no metadata")
	}
	if meta.Feed == nil {
		meta.Feed = &FeedPortalMetadata{Kind: kind, AuthorID: authorID}
		var saveErr error
		withFeedVarsLock(&tc.feedVarsLock, func() { saveErr = portal.Save(ctx) })
		if saveErr != nil {
			return nil, fmt.Errorf("save feed portal metadata: %w", saveErr)
		}
	}
	// Create the Matrix room synchronously on first sight. Queued message
	// events for a portal without a room are dropped by bridgev2, and the
	// async ChatResync path can lag behind the delivery loop.
	if portal.MXID == "" {
		if err := portal.CreateMatrixRoom(ctx, tc.userLogin, tc.feedChatInfo(portal)); err != nil {
			return nil, fmt.Errorf("create feed room: %w", err)
		}
	} else {
		// Repair rooms created before feed rooms gained a proper member
		// list/capabilities: syncing ChatInfo joins the login owner, pushes
		// updated room features, and sets the room avatar. No-ops once the
		// room state matches. (The post-warm sync in feedPollOnce is a
		// second, deliberately separate refresh: it runs after the author
		// cache warms, this one runs before the fetch.)
		portal.UpdateInfo(ctx, tc.feedChatInfo(portal), tc.userLogin, nil, time.Time{})
	}
	if portal.MXID != "" {
		if dp := tc.userLogin.User.DoublePuppet(ctx); dp != nil {
			if err := dp.EnsureJoined(ctx, portal.MXID); err != nil {
				zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to ensure login owner joined feed room")
			}
		}
	}
	// Best-effort: put the feed room in the login's personal filtering
	// space, like DM portals created via the resync path.
	if portal.MXID != "" && !portal.InSpace {
		userPortal := &database.UserPortal{
			UserMXID: tc.userLogin.UserMXID,
			LoginID:  tc.userLogin.ID,
			Portal:   portal.PortalKey,
		}
		if aerr := tc.userLogin.AddPortalToSpace(ctx, portal, userPortal); aerr != nil {
			zerolog.Ctx(ctx).Warn().Err(aerr).Msg("Failed to add feed portal to space")
		}
	}
	return portal, nil
}

func (tc *TwitterClient) feedVariables(portal *bridgev2.Portal) *feed.Variables {
	// Snapshot under the client vars lock: the poll loop is a separate
	// goroutine from `feed set`; returning the live pointer let a setter
	// swap a slice header mid-Filter (data race). Callers get a copy.
	tc.feedVarsLock.Lock()
	defer tc.feedVarsLock.Unlock()
	if fm := feedMetaOf(portal); fm != nil && fm.Variables != nil {
		cp := *fm.Variables
		if fm.Variables.BlockedUsers != nil {
			cp.BlockedUsers = append([]string(nil), fm.Variables.BlockedUsers...)
		}
		if fm.Variables.BlockedKeywords != nil {
			cp.BlockedKeywords = append([]string(nil), fm.Variables.BlockedKeywords...)
		}
		return &cp
	}
	return &feed.Variables{}
}

// fetchTimelinePage performs one HomeLatestTimeline fetch via twittermeow.
func (tc *TwitterClient) fetchTimelinePage(ctx context.Context, count int, cursor string) (*feed.Page, error) {
	return tc.fetchTimelinePageForKind(ctx, "home", count, cursor)
}

// fetchTimelinePageForKind fetches one page for a mirror kind: "home"
// is the chronological Following timeline, "foryou" is the algorithmic
// HomeTimeline (suggested posts; parser still hard-drops promoted).
// Breakouts (and the default) ride the followers timeline.
func (tc *TwitterClient) fetchTimelinePageForKind(ctx context.Context, kind string, count int, cursor string) (*feed.Page, error) {
	params := twittermeow.HomeTimelineParams{
		Count:                  count,
		IncludePromotedContent: false,
		LatestControlAvailable: true,
		WithCommunity:          true,
		Cursor:                 cursor,
	}
	var body []byte
	var err error
	if kind == "foryou" {
		body, err = tc.client.FetchHomeTimelinePage(ctx, tc.connector.Config.Feed.ForYouQueryID(), params)
	} else {
		body, err = tc.client.FetchHomeLatestTimelinePage(ctx, tc.connector.Config.Feed.QueryID(), params)
	}
	if err != nil {
		return nil, err
	}
	return feed.ParseTimelinePage(body)
}

// warmFeedAuthorCache backfills user records for every author ID
// the timeline payload didn't embed a screen name for (outer,
// repost-original, quoted). Conversion reads the cache via
// screenNameForID / getDisplayNameForUser, so warming here keeps
// headers and Forwarded-by lines from ever rendering raw UIDs
// when X does answer the lookup. Best-effort: failures log and
// the existing fallbacks apply (never blocks delivery).
func (tc *TwitterClient) warmFeedAuthorCache(ctx context.Context, posts []*feed.Post) {
	missing := feed.AuthorIDsNeedingResolution(posts)
	if len(missing) == 0 {
		return
	}
	if err := tc.ensureUsersInCacheByID(ctx, missing); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Int("count", len(missing)).Msg("Failed to backfill feed author profiles; headers may show IDs this poll")
	}
}

// cacheFeedAuthors merges timeline authors into the connector user cache so
// ghost profiles resolve through the existing GetUserInfo path.
func (tc *TwitterClient) cacheFeedAuthors(posts []*feed.Post) {
	users := feed.AuthorUsers(posts)
	if len(users) == 0 {
		return
	}
	tc.userCacheLock.Lock()
	defer tc.userCacheLock.Unlock()
	for id, u := range users {
		mergeXChatUser(tc.userCache, id, u)
	}
}

// feedAuthorLabel resolves the display label for a post's effective
// author: (name, handle). Name falls back to "@handle", then the
// numeric ID. Never includes a "(Twitter)" suffix — the feed room
// branding already says X, and the ghost name carries the title.
func feedAuthorLabel(post *feed.Post) (string, string) {
	return feedAuthorLabelLookup(post, nil)
}

// feedAuthorLabelLookup is feedAuthorLabel with an injected user
// lookup (by author ID). The lookup must consult the warmed user
// cache: timeline payloads sometimes omit the embedded author
// record entirely, and the numeric ID must never render as the
// label when the cache knows the author.
func feedAuthorLabelLookup(post *feed.Post, lookup func(id string) (name, handle string)) (string, string) {
	if post == nil {
		return "", ""
	}
	eff := post.EffectiveAuthor()
	// Author record may live on the effective post (repost original)
	// or on the outer post (sharer attribution uses the outer).
	name, handle := "", ""
	if eff.Author != nil {
		name = eff.Author.Name
		handle = eff.Author.ScreenName
	}
	if (name == "" || handle == "") && lookup != nil {
		if cn, ch := lookup(eff.AuthorID); cn != "" || ch != "" {
			if name == "" {
				name = cn
			}
			if handle == "" {
				handle = ch
			}
		}
	}
	if name == "" && handle != "" {
		name = "@" + handle
	}
	if name == "" {
		name = eff.AuthorID
	}
	return name, handle
}

// cachedAuthorLabel resolves (name, handle) for an author ID from
// the connector user cache (warmed by warmFeedAuthorCache).
func (tc *TwitterClient) cachedAuthorLabel(id string) (string, string) {
	if id == "" {
		return "", ""
	}
	tc.userCacheLock.RLock()
	defer tc.userCacheLock.RUnlock()
	u := tc.userCache[id]
	if u == nil {
		return "", ""
	}
	return u.Name, u.ScreenName
}

// resolveProfileURL builds a WORKING profile URL. x.com/<numeric-id>
// returns 404 (verified live), and /i/user/<id> bounces guests to a
// login wall — so the screen name must be resolved from the author
// record or the user cache. Last resort: the post permalink's
// handle (PermalinkFor uses "i" when unknown).
func (tc *TwitterClient) resolveProfileURL(post *feed.Post) string {
	if post == nil {
		return "https://x.com/"
	}
	eff := post.EffectiveAuthor()
	if eff.Author != nil && eff.Author.ScreenName != "" {
		return "https://x.com/" + eff.Author.ScreenName
	}
	if sn := tc.screenNameForID(eff.AuthorID); sn != "" {
		return "https://x.com/" + sn
	}
	if eff.Permalink != "" {
		// https://x.com/<handle>/status/<id> — reuse its handle part,
		// unless it's the "i" placeholder (no handle known).
		rest := strings.TrimPrefix(eff.Permalink, "https://x.com/")
		if i := strings.Index(rest, "/status/"); i > 0 && rest[:i] != "i" {
			return "https://x.com/" + rest[:i]
		}
	}
	// Unresolvable: return "" so callers omit the profile link
	// entirely. NEVER point (profile) at the post — Keith's rule:
	// a profile button that opens the post is worse than none.
	return ""
}

// parentQuoteLines renders the "post this replies to" block for a
// reply whose parent is not threaded in this room. parent may be
// nil (payload withheld the body): the fallback still links to the
// parent post so the reply is never context-free.
// feedOverflowLinks gathers direct-video overflow links from the
// effective post chain (outer, repost original, quoted author) —
// the same posts mediaAttachments/quotedMediaAttachments collected
// overflow onto during ToMessageData.
func feedOverflowLinks(post *feed.Post) []feed.OverflowLink {
	if post == nil {
		return nil
	}
	var out []feed.OverflowLink
	out = append(out, post.OverflowLinks...)
	if eff := post.EffectiveAuthor(); eff != nil && eff != post {
		out = append(out, eff.OverflowLinks...)
	}
	if q := post.QuotedPost(); q != nil {
		if eff := q.EffectiveAuthor(); eff != nil {
			out = append(out, eff.OverflowLinks...)
		}
	}
	return out
}

func linkLabel(url string) string {
	if url == "" {
		return "video"
	}
	return "video file"
}

func parentQuoteLines(parent *feed.Post, parentID string, lookup func(id string) (name, handle string)) (string, string, bool) {
	if parentID == "" {
		return "", "", false
	}
	if parent != nil {
		name, handle := feedAuthorLabelLookup(parent, lookup)
		link := parent.Permalink
		if link == "" {
			link = feed.PermalinkFor(handle, parentID)
		}
		label := "@" + handle
		if handle == "" {
			label = name
		}
		body := "> " + label + ": " + strings.ReplaceAll(parent.Text, "\n", "\n> ") +
			"\n> " + link
		htmlBlock := "<blockquote>" + strings.ReplaceAll(escapeFeedHTML(parent.Text), "\n", "<br>") +
			"<br>Replying to " + escapeFeedHTML(label) +
			` <a href="` + link + `">(link)</a></blockquote>`
		htmlBlock = strings.ReplaceAll(htmlBlock, "\n", "<br>")
		return body, htmlBlock, true
	}
	link := feed.PermalinkFor("", parentID)
	body := "Replying to " + link
	htmlBlock := `Replying to <a href="` + link + `">(link)</a>`
	return body, htmlBlock, true
}

// threadRootDecision decides whether to thread a post under its
// conversation root: module replies thread when the root resolves;
// lone replies thread when their parent/root resolves in-room.
func threadRootDecision(inModule bool, conversationID, postID, replyToID string, rootResolvable bool) bool {
	if !rootResolvable || postID == "" {
		return false
	}
	if inModule {
		return conversationID != "" && conversationID != postID
	}
	return replyToID != ""
}

// threadRootFor returns the conversation root ID to test/thread
// under: the module root for bundled posts, else the reply parent.
func threadRootFor(post *feed.Post) string {
	if post == nil {
		return ""
	}
	if post.InThreadModule {
		return post.ConversationID
	}
	if post.ReplyToID != "" {
		return post.ReplyToID
	}
	return ""
}

// resolveThreadRoot decides the thread root message ID for a post and
// whether it should thread at all. Module replies thread under the
// conversation root when it resolves in this room (stored here or in
// the current batch). Lone replies thread under their parent only
// when the parent resolves as a root; a parent already threaded under
// another root resolves through to that ultimate root (Matrix threads
// cannot nest). Anything else returns ok=false: the reply relation
// and the parent-quote fallback carry the context instead.
func (tc *TwitterClient) resolveThreadRoot(ctx context.Context, portal *bridgev2.Portal, post *feed.Post, batch map[string]networkid.MessageID) (networkid.MessageID, bool) {
	rootID := threadRootFor(post)
	if rootID == "" || !threadRootDecision(post.InThreadModule, post.ConversationID, post.ID, post.ReplyToID, true) {
		return "", false
	}
	if !post.InThreadModule {
		// Lone reply: if the parent is itself threaded in this room,
		// thread under the parent's ultimate root instead of nesting
		// a thread inside a thread.
		if parent := tc.storedThreadRoot(ctx, portal, rootID); parent != "" {
			rootID = parent
		}
	}
	if !tc.threadRootResolvable(ctx, portal, rootID, batch) {
		return "", false
	}
	return feedThreadRootID(string(portal.PortalKey.ID), rootID, ""), true
}

// storedThreadRoot returns the ultimate thread root tweet ID recorded
// for a stored message in this portal, or "" when the message is not
// stored here or is itself a root.
func (tc *TwitterClient) storedThreadRoot(ctx context.Context, portal *bridgev2.Portal, tweetID string) string {
	local := feedMessageID(string(portal.PortalKey.ID), tweetID)
	msg, err := tc.connector.br.DB.Message.GetFirstPartByID(ctx, portal.Receiver, local)
	if err != nil || msg == nil {
		return ""
	}
	if msg.ThreadRoot == "" {
		return ""
	}
	return bareTweetID(string(msg.ThreadRoot))
}

// convertFeedPost converts one post through the shared DM conversion path.
// Attachment download/re-host happens inside twitterAttachmentToMatrix.
// conversionDeadlineErr reports the per-post conversion deadline:
// convertToMatrix degrades failed attachments to notice parts and
// still returns parts, so without this check a hung upload would be
// delivered broken and never retried. Pure/testable core.
func conversionDeadlineErr(ctx context.Context, postID string) error {
	if ctx.Err() != nil {
		return fmt.Errorf("feed conversion timed out for post %s: %w", postID, ctx.Err())
	}
	return nil
}

func (tc *TwitterClient) convertFeedPost(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, post *feed.Post) (*bridgev2.ConvertedMessage, error) {
	return tc.convertFeedPostInBatch(ctx, portal, intent, post, nil)
}

// convertFeedPostInBatch is convertFeedPost with the current backfill
// batch available for reply resolution (parents converted in the same
// response aren't in the DB yet).
// renumberConvertedParts reassigns part IDs by final position
// (first "", then "1", "2", ...). Decoration passes that prepend
// or append parts after convertToMatrix numbered them would
// otherwise leave duplicate IDs, which bridgev2 cannot persist
// (UNIQUE constraint on bridge_id/room_receiver/id/part_id) even
// though it still sends the bubbles.
func renumberConvertedParts(parts []*bridgev2.ConvertedMessagePart) {
	for i, part := range parts {
		if part == nil {
			continue
		}
		if i == 0 {
			part.ID = ""
		} else {
			part.ID = networkid.PartID(strconv.Itoa(i))
		}
	}
}

// firstTextPart returns the first converted part carrying text (or
// a media caption), or nil. Shared by the decoration passes below
// (parent quote, quote block, link line, forwarded-by).
func firstTextPart(parts []*bridgev2.ConvertedMessagePart) *event.MessageEventContent {
	for _, part := range parts {
		c := part.Content
		if c == nil || (c.Body == "" && !c.MsgType.IsMedia()) {
			continue
		}
		return c
	}
	return nil
}

func (tc *TwitterClient) convertFeedPostInBatch(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, post *feed.Post, batch map[string]networkid.MessageID) (*bridgev2.ConvertedMessage, error) {
	// Quoted media parts are appended LAST by convertToMatrix (its
	// attachments are converted in order and the text part merges
	// into the FIRST media part), so remember the tail slice here.
	quotedMediaCount := 0
	if q := post.QuotedPost(); q != nil {
		// Count only non-nil media: a nil entry converts to no part,
		// and detaching by a stale count would steal an outer part.
		for _, m := range q.EffectiveAuthor().Media {
			if m != nil {
				quotedMediaCount++
			}
		}
	}
	convCtx, convCancel := context.WithTimeout(ctx, 90*time.Second)
	defer convCancel()
	converted := tc.convertToMatrix(convCtx, portal, intent, post.ToMessageData())
	if err := conversionDeadlineErr(convCtx, post.ID); err != nil {
		return nil, err
	}
	if converted == nil || len(converted.Parts) == 0 {
		return nil, fmt.Errorf("feed conversion produced no parts for post %s", post.ID)
	}
	// Reply target: convertToMatrix wired ReplyData through MakeMessageID
	// (bare tweet ID, home identity). In a breakout the same post lives
	// under its portal-scoped ID, so re-point the reply there; when the
	// target only exists in home, feedReplyID falls back to the bare ID.
	if converted.ReplyTo != nil && converted.ReplyTo.MessageID == networkid.MessageID(post.ReplyToID) && post.ReplyToID != "" {
		resolved := tc.feedReplyIDInBatch(ctx, portal, post.ReplyToID, batch)
		converted.ReplyTo.MessageID = resolved
	}
	// Thread context: posts inside a TimelineTimelineModule (and not the
	// root itself) thread under the conversation root, so Beeper shows
	// the continuation in a thread pane instead of a lone fragment.
	// ThreadRoot is set only when the root will exist in this room
	// (stored here or converted earlier in this batch): a module root
	// dropped by this room's filter, or a breakout reply under
	// someone else's root, must not fabricate a phantom thread. Lone
	// replies resolve through a threaded parent to its ultimate root
	// (Matrix threads cannot nest), and thread only when that root
	// resolves; otherwise the reply relation + parent-quote fallback
	// below carries the context. The reply relation above still
	// applies for non-threaded replies.
	threaded := false
	if rootID, ok := tc.resolveThreadRoot(ctx, portal, post, batch); ok {
		converted.ThreadRoot = &rootID
		threaded = true
	}
	// Detach quoted-media parts (the tail convertToMatrix appended)
	// so the (profile) (link) / Forwarded-by appends land on the
	// outer post's first text part, not a quoted attachment.
	var quotedParts []*bridgev2.ConvertedMessagePart
	if quotedMediaCount > 0 && len(converted.Parts) > quotedMediaCount {
		quotedParts = converted.Parts[len(converted.Parts)-quotedMediaCount:]
		converted.Parts = converted.Parts[:len(converted.Parts)-quotedMediaCount]
	}
	// Parent quote on the first text part (when the reply is not
	// threaded in-room) goes ABOVE the text. No author header line:
	// Beeper already shows sender name/handle + timestamp above
	// every bubble, so an in-body header only duplicated them
	// (Keith, 2026-12-13: "lets get rid of this line entirely").
	parent := tc.feedParentPostFor(post, batch)
	if c := firstTextPart(converted.Parts); c != nil && !threaded && post.ReplyToID != "" {
		if bodyBlock, htmlBlock, ok := parentQuoteLines(parent, post.ReplyToID, tc.cachedAuthorLabel); ok {
			c.Body = bodyBlock + "\n" + c.Body
			if c.FormattedBody != "" {
				c.Format = event.FormatHTML
				c.FormattedBody = htmlBlock + c.FormattedBody
			}
		}
	}
	// Inline quoted post: blockquote with quoted author + text,
	// placed BEFORE the (profile)(link) last line and the
	// Forwarded-by attribution so reading order is: text, quote,
	// links, forwarded-by. Quoted media parts follow as their own
	// messages. A repost of a quote keeps both.
	if q := post.QuotedPost(); q != nil {
		eff := q.EffectiveAuthor()
		name := quotedAuthorNameLookup(eff, tc.cachedAuthorLabel)
		// Only append to a text part: on a media-only outer post the
		// first text-bearing part is the media caption, and the
		// quote would masquerade as that image's caption. The
		// quoted media parts (appended below) carry their own
		// context line instead.
		quoteBody := "\n> " + strings.ReplaceAll(eff.Text, "\n", "\n> ") + "\nQuoted from " + name
		quoteHTML := "<blockquote>" + strings.ReplaceAll(escapeFeedHTML(eff.Text), "\n", "<br>") +
			"<br>Quoted from " + escapeFeedHTML(name) + "</blockquote>"
		if c := firstTextPart(converted.Parts); c != nil && c.MsgType == event.MsgText {
			c.Body += quoteBody
			if c.FormattedBody != "" {
				c.Format = event.FormatHTML
				c.FormattedBody += quoteHTML
			}
		} else if len(converted.Parts) > 0 {
			// Media-only outer post: the first text-bearing part is a
			// media caption, and appending there would masquerade the
			// quote as that image's caption. Prepend a text part
			// carrying the quote above the media instead.
			converted.Parts = append([]*bridgev2.ConvertedMessagePart{{
				Type: event.EventMessage,
				Content: &event.MessageEventContent{
					MsgType:       event.MsgText,
					Body:          strings.TrimPrefix(quoteBody, "\n"),
					Format:        event.FormatHTML,
					FormattedBody: quoteHTML,
				},
			}}, converted.Parts...)
		}
	}
	// Oversize-video overflow: when the best variant didn't fit the
	// mirror cap, the attachment was skipped (never downgraded).
	// Surface the direct video URL (original quality) with the size
	// and the reason, above the (profile)(link) line.
	if links := feedOverflowLinks(post); len(links) > 0 {
		var bodyLines, htmlLines []string
		for _, l := range links {
			bodyLines = append(bodyLines, fmt.Sprintf("Video too large to mirror (%s) — watch original quality: %s", l.Size, l.URL))
			htmlLines = append(htmlLines, "Video too large to mirror ("+escapeFeedHTML(l.Size)+") — watch original quality: <a href=\""+escapeFeedHTML(l.URL)+"\">"+escapeFeedHTML(linkLabel(l.URL))+"</a>")
		}
		bodyBlock := strings.Join(bodyLines, "\n")
		htmlBlock := strings.Join(htmlLines, "<br>")
		if c := firstTextPart(converted.Parts); c != nil {
			c.Body += "\n" + bodyBlock
			if c.FormattedBody != "" {
				c.Format = event.FormatHTML
				c.FormattedBody += "<br>" + htmlBlock
			}
		} else if len(converted.Parts) == 0 {
			converted.Parts = append(converted.Parts, &bridgev2.ConvertedMessagePart{
				Type: event.EventMessage,
				Content: &event.MessageEventContent{
					MsgType:       event.MsgText,
					Body:          bodyBlock,
					Format:        event.FormatHTML,
					FormattedBody: htmlBlock,
				},
			})
		}
	}
	// Append "(profile) (link)" as the last line on the first part that
	// carries text (caption parts included): visible text stays short,
	// the hrefs point at the author's profile and the post itself.
	// Body gets the real URLs (plain-text clients); FormattedBody gets
	// the short linked labels.
	profileURL := tc.resolveProfileURL(post)
	if c := firstTextPart(converted.Parts); c != nil {
		linkLine := post.Permalink
		if profileURL != "" {
			linkLine = profileURL + " " + post.Permalink
		}
		c.Body += "\n" + linkLine
		var htmlLine string
		if profileURL != "" {
			htmlLine = "<a href=\"" + profileURL + "\">(profile)</a> <a href=\"" + post.Permalink + "\">(link)</a>"
		} else {
			htmlLine = "<a href=\"" + post.Permalink + "\">(link)</a>"
		}
		switch {
		case c.FormattedBody != "":
			// Rich HTML already rendered (mentions/links/forward notice):
			// append the linked line, don't re-render.
			c.FormattedBody += "<br>" + htmlLine
			c.Format = event.FormatHTML
		default:
			// Media caption or plain text with no rendered HTML yet:
			// render Body (minus the URL line) then append the linked
			// line. Never EnsureHasHTML on media (moves Body→FileName).
			c.Format = event.FormatHTML
			c.FormattedBody = event.TextToHTML(strings.TrimSuffix(c.Body, "\n"+linkLine)) + "<br>" + htmlLine
		}
	}
	// Reposts: the DM conversion path stamps a bare "↷ Forwarded"
	// notice (msgconv.markForwarded) and shows the ORIGINAL author
	// as sender, so the reposter is invisible. Name them on the
	// same first text part, after the (profile) (link) line.
	if len(converted.Parts) > 0 && post.IsRepost {
		name := reposterDisplayName(post, tc.reposterCachedName(post.AuthorID))
		if name != "" {
			if c := firstTextPart(converted.Parts); c != nil {
				c.Body += "\n↷ Forwarded by " + name
				if c.FormattedBody != "" {
					c.Format = event.FormatHTML
					c.FormattedBody += "<br>↷ Forwarded by " + escapeFeedHTML(name)
				}
			}
		}
	}
	if len(quotedParts) > 0 {
		converted.Parts = append(converted.Parts, quotedParts...)
	}
	// The quote-only branch above prepends a text part after
	// convertToMatrix assigned IDs by position. Renumber every
	// part from its final position so a prepended quote and the
	// existing first media part cannot both claim part_id="".
	// Duplicate IDs make bridgev2 send the second bubble but fail
	// to persist it, breaking reply/like/retry identity for that
	// media part and leaving the sender name/profile/link only on
	// the quote bubble.
	renumberConvertedParts(converted.Parts)
	return converted, nil
}

// feedParentPostFor resolves the bundled parent post for a reply.
// Timeline payloads do not carry the parent body for lone replies
// today (store has MXID only, no content), so this returns the
// in-batch parent when converted this round, else nil and the
// caller renders the link fallback. Stored-body recovery would
// need a homeserver fetch by MXID; not done (no fetch-on-read rule).
func (tc *TwitterClient) feedParentPostFor(post *feed.Post, batch map[string]networkid.MessageID) *feed.Post {
	if post == nil || post.ReplyToID == "" || batch == nil {
		return nil
	}
	if _, ok := batch[post.ReplyToID]; ok {
		// Parent is in this batch AND threaded in-room (caller only
		// queries when not threaded), so a quote would duplicate.
		return nil
	}
	return nil
}

// quotedAuthorName names a quoted post's author for the quote block.
func quotedAuthorName(post *feed.Post) string {
	return quotedAuthorNameLookup(post, nil)
}

// quotedAuthorNameLookup falls back to the injected user lookup
// (warmed cache) when the quoted post's embedded record lacks a
// name — same never-numeric rule as feedAuthorLabel.
func quotedAuthorNameLookup(post *feed.Post, lookup func(id string) (name, handle string)) string {
	if post == nil {
		return ""
	}
	// Merge rule (same as feedAuthorLabelLookup): a cached display
	// name beats an embedded handle-only record.
	name, handle := "", ""
	if post.Author != nil {
		name = post.Author.Name
		handle = post.Author.ScreenName
	}
	if lookup != nil {
		if cn, ch := lookup(post.AuthorID); cn != "" || ch != "" {
			if name == "" {
				name = cn
			}
			if handle == "" {
				handle = ch
			}
		}
	}
	if name != "" {
		return name
	}
	if handle != "" {
		return "@" + handle
	}
	if post.AuthorID != "" {
		return post.AuthorID
	}
	return ""
}

func escapeFeedHTML(s string) string { return html.EscapeString(s) }

func (tc *TwitterClient) feedEventSender(post *feed.Post) bridgev2.EventSender {
	effective := post
	if post.IsRepost && post.RepostOf != nil {
		effective = post.RepostOf
	}
	// Ghost names/avatars reach the room through feedChatInfo's member
	// list (bridgev2 syncParticipants -> ghost.UpdateInfo), not through
	// EventSender, which carries no UserInfo in this bridgev2 version.
	return tc.MakeEventSender(effective.AuthorID)
}

// cachedUser returns the cached user record for an ID, or nil.
func (tc *TwitterClient) cachedUser(id string) *types.User {
	if id == "" {
		return nil
	}
	tc.userCacheLock.RLock()
	defer tc.userCacheLock.RUnlock()
	return tc.userCache[id]
}

// backfillPostSendable reports whether bridgev2's forward sender
// will keep this post by tweet-ID order (kept for the covered-
// prefix commit, where ID order defines the boundary). Thread-root
// indexing uses the timestamp predicate below instead: the sender
// cuts off by timestamp, not by ID.
func backfillPostSendable(post *feed.Post, forward bool, anchorID string) bool {
	if post == nil {
		return false
	}
	if !forward || anchorID == "" {
		return true
	}
	return compareTweetIDs(post.ID, anchorID) >= 0
}

// backfillPostSendableTS matches the pinned sender's forward cutoff
// (portalbackfill.cutoffMessages): messages with a timestamp
// strictly before the anchor's stored timestamp are dropped; a
// same-second post with a lower ID is KEPT (verified in pinned
// bridgev2). Indexing roots uses this predicate; anchor-ID dedup
// stays separate.
func backfillPostSendableTS(post *feed.Post, forward bool, anchorTS time.Time) bool {
	if post == nil {
		return false
	}
	if !forward || anchorTS.IsZero() {
		return true
	}
	return !post.CreatedAt.Before(anchorTS)
}

// coveredPrefixID returns the watermark-safe commit boundary for a
// fetched page: the successful prefix above current, where posts
// the forward sender will drop (before the anchor) count as NOT
// covered -- converting them must not let the watermark jump over
// an unsent post. Pure core for tests.
func coveredPrefixID(posts []*feed.Post, succeeded map[string]bool, forward bool, anchorID, current string) string {
	sendable := make(map[string]bool, len(posts))
	for _, post := range posts {
		if post == nil {
			continue
		}
		sendable[post.ID] = backfillPostSendable(post, forward, anchorID)
	}
	effective := make(map[string]bool, len(succeeded))
	for id, ok := range succeeded {
		effective[id] = ok && sendable[id]
	}
	return successfulPrefixID(posts, effective, current)
}

// feedFetchMessages serves FetchMessages for feed portals: forward = poll
// catch-up / seed, backward = scroll-up pagination. Filters (incl. the
// hard no-ads rule, applied in the parser) apply on every path.
func (tc *TwitterClient) feedFetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	portal := params.Portal
	fm := feedMetaOf(portal)
	if fm == nil {
		return nil, fmt.Errorf("feed portal missing feed metadata")
	}
	log := zerolog.Ctx(ctx).With().Str("feed_kind", fm.Kind).Logger()

	count := params.Count
	if count <= 0 {
		count = 50
	}
	if count > 100 {
		count = 100
	}

	// Snapshot the error this operation started with: the
	// completion callback (which can run long after a live poll
	// recorded a newer fetch error) must only clear an error that
	// is still the one present when this fetch began.
	errRevAtStart := errorRevisionLocked(&tc.feedVarsLock, fm)
	cursor := string(params.Cursor)
	if !params.Forward && cursor == "" && fm.LastBottomCursor != "" {
		// Seed only: bridgev2's backfill task passes an explicit cursor
		// for every subsequent backward request (task.Cursor =
		// resp.Cursor), and the poller no longer overwrites this field,
		// so a cursorless request here is always a fresh scroll-up.
		cursor = fm.LastBottomCursor
	}

	page, err := tc.fetchTimelinePageForKind(ctx, fm.Kind, count, cursor)
	if err != nil {
		tc.noteFeedError(ctx, portal, err)
		return nil, err
	}
	tc.warmFeedAuthorCache(ctx, page.Posts)
	tc.cacheFeedAuthors(page.Posts)

	vars := tc.feedVariables(portal)
	posts := vars.Filter(page.Posts)

	// Breakout rooms only deliver their author's posts.
	if fm.Kind == "author" && fm.AuthorID != "" {
		filtered := make([]*feed.Post, 0, len(posts))
		for _, p := range posts {
			eff := p
			if p.IsRepost && p.RepostOf != nil {
				eff = p.RepostOf
			}
			if eff.AuthorID == fm.AuthorID || p.AuthorID == fm.AuthorID {
				filtered = append(filtered, p)
			}
		}
		posts = filtered
	}

	// Forward fetches dedupe against already-bridged ids around the anchor.
	// The anchor's stored ID is portal-scoped in breakouts; key the dedup
	// by its bare tweet ID so the anchor post itself is actually removed.
	anchorID := ""
	var anchorTS time.Time
	if params.Forward && params.AnchorMessage != nil {
		anchorID = bareTweetID(string(params.AnchorMessage.ID))
		anchorTS = params.AnchorMessage.Timestamp
		seen := map[string]bool{anchorID: true}
		posts = feed.DedupAfter(posts, seen)
	}

	// Incremental batch: a post enters the resolvable set only AFTER
	// successful conversion. Indexing the whole filtered page upfront
	// would let a reply thread under a root that produced no parts
	// (or is later dropped by the sender cutoff) -- a dangling root.
	batchIDs := make(map[string]networkid.MessageID, len(posts))
	msgs := make([]*bridgev2.BackfillMessage, 0, len(posts))
	succeeded := make(map[string]bool, len(posts))
	for _, p := range posts {
		converted, err := tc.convertFeedPostInBatch(ctx, portal, tc.feedIntent(), p, batchIDs)
		if err != nil {
			log.Warn().Err(err).Str("tweet_id", p.ID).Msg("Failed to convert feed post")
			// Record retry work BEFORE the completion callback can
			// commit any watermark: a skipped post must stay
			// retryable, never silently jumped over.
			tc.recordFeedConversionFailure(ctx, portal, p.ID, cursor)
			continue
		}
		succeeded[p.ID] = true
		// Backfill deliveries count as seen in this room too — but
		// only when the forward sender keeps the post (same predicate
		// as batch indexing below); dropped posts must not join the
		// roster.
		if backfillPostSendableTS(p, params.Forward, anchorTS) {
			if fm2 := feedMetaOf(portal); fm2 != nil {
				if ea := p.EffectiveAuthor().AuthorID; ea != "" {
					withFeedVarsLock(&tc.feedVarsLock, func() { recordSeenAuthorLocked(fm2, ea) })
				}
			}
		}
		// Index only posts the forward sender will keep: a root
		// before the anchor is dropped by bridgev2, and a later
		// reply threading under it would reference a missing root.
		// Stored roots already in the portal stay resolvable via DB.
		if backfillPostSendableTS(p, params.Forward, anchorTS) {
			batchIDs[p.ID] = feedMessageID(string(portal.PortalKey.ID), p.ID)
		}
		msgs = append(msgs, &bridgev2.BackfillMessage{
			ConvertedMessage: converted,
			Sender:           tc.feedEventSender(p),
			ID:               feedMessageID(string(portal.PortalKey.ID), p.ID),
			Timestamp:        p.CreatedAt,
		})
	}

	// Poll state (watermark + bottom cursor) is persisted ONLY in the
	// completion callback: bridgev2 calls it after the batch has been
	// sent (BatchSend success), and never when the send fails. Saving
	// here would advance the watermark past posts the room never got,
	// and the live poll would then skip them permanently. The callback
	// also fires on the empty/post-cutoff paths in bridgev2, which is
	// fine: those mean "nothing (more) to deliver from this page".
	// Successful-prefix only: a conversion failure mid-page stops
	// the watermark at the last contiguous success, so the failed
	// post (recorded for retry above) is never jumped over.
	newestOK := coveredPrefixID(posts, succeeded, params.Forward, anchorID, watermarkOf(&tc.feedVarsLock, fm))
	// A forward page that does not reach the previous watermark must
	// not move it: committing its newest ID (300 over watermark 100,
	// page 251-300) would skip 101-250 forever. Only commit when the
	// page's oldest post is at/below the old watermark (coverage).
	if params.Forward && len(posts) > 0 {
		oldWM := watermarkOf(&tc.feedVarsLock, fm)
		// Coverage is proven by ordinary entries only, exactly as
		// in the live collector: a bundled thread root below the
		// watermark must not let this page commit past an
		// unfetched interval above it.
		if oldWM != "" && !pageCoversWatermark(page.Posts, oldWM) {
			newestOK = oldWM
		}
	}
	bottomCursor := page.BottomCursor
	complete := func() {
		changed := false
		// Backward fetches (scroll-up) NEVER advance the live watermark:
		// a cursorless backward page can deliver IDs above the live
		// boundary (191-200 with watermark 100) without covering the
		// interval below it (101-190); committing 200 would make the
		// next poll skip that interval forever. Only forward fetches
		// (and live polls) advance it, and only to a covered boundary.
		// commitWatermark takes feedVarsLock internally -- the same
		// lock the live poll uses around its compare+write -- so the
		// comparison and assignment are atomic in both paths.
		if params.Forward {
			if commitWatermark(&tc.feedVarsLock, fm, newestOK) {
				changed = true
			}
		}
		// The scroll seed cursor is written only by backward fetches
		// (or to initialize an empty seed): a forward fetch returning a
		// head cursor must not replace an established backward
		// continuation (B3 -> B1 would rescan pages on next scroll-up).
		// Compare+write under feedVarsLock: the live poll holds the
		// same lock around its metadata writes, and a bare read here
		// raced it (RevEngine round-3 #11).
		withFeedVarsLock(&tc.feedVarsLock, func() {
			if bottomCursor != "" && bottomCursor != fm.LastBottomCursor && (!params.Forward || fm.LastBottomCursor == "") {
				fm.LastBottomCursor = bottomCursor
				changed = true
			}
		})
		if clearLastErrorIfRevision(&tc.feedVarsLock, fm, errRevAtStart) {
			changed = true
		}
		if changed {
			// Save marshals live metadata (RetryOrigins included):
			// hold feedVarsLock across it so a concurrent poll
			// retry write cannot race the marshal.
			withFeedVarsLock(&tc.feedVarsLock, func() {
				if err := portal.Save(ctx); err != nil {
					log.Warn().Err(err).Msg("Failed to save feed poll state")
				}
			})
		}
	}

	hasMore := page.BottomCursor != "" && page.BottomCursor != cursor
	return &bridgev2.FetchMessagesResponse{
		Messages:         msgs,
		Cursor:           networkid.PaginationCursor(page.BottomCursor),
		HasMore:          hasMore,
		Forward:          params.Forward,
		MarkRead:         params.Forward && params.AnchorMessage == nil,
		CompleteCallback: complete,
	}, nil
}

// feedIntent returns the Matrix intent for converting a feed post, matching
// DM backfill (conversion only uploads media; bridgev2 sends as ghosts).
func (tc *TwitterClient) feedIntent() bridgev2.MatrixAPI {
	return tc.connector.br.Bot
}

func (tc *TwitterClient) noteFeedError(ctx context.Context, portal *bridgev2.Portal, err error) {
	fm := feedMetaOf(portal)
	if fm == nil {
		return
	}
	setLastError(&tc.feedVarsLock, fm, err.Error())
	withFeedVarsLock(&tc.feedVarsLock, func() {
		if saveErr := portal.Save(ctx); saveErr != nil {
			zerolog.Ctx(ctx).Warn().Err(saveErr).Msg("Failed to save feed error state")
		}
	})
}

// feedChatInfo builds static room info for a feed portal.
func (tc *TwitterClient) feedChatInfo(portal *bridgev2.Portal) *bridgev2.ChatInfo {
	fm := feedMetaOf(portal)
	name := "feed - followers"
	topic := "Chronological X home timeline (following, no ads). Feed mirror room."
	if fm != nil && fm.Kind == "foryou" {
		name = "feed - for you"
		topic = "Algorithmic X 'For You' timeline (suggested posts, no ads). Feed mirror room."
	}
	if fm != nil && fm.Kind == "author" {
		name = "X: @" + tc.screenNameForID(fm.AuthorID)
		if name == "X: @" {
			name = "X author " + fm.AuthorID
		}
		topic = "Posts by this author from your X home timeline (no ads)."
	}
	roomType := database.RoomTypeDefault
	xIcon := &bridgev2.Avatar{MXC: id.ContentURIString("mxc://maunium.net/kbYtMeRPvXehbHXZtvOnUcyu")}
	if tc.connector == nil || !tc.connector.Config.X {
		xIcon = &bridgev2.Avatar{MXC: id.ContentURIString("mxc://maunium.net/HVHcnusJkQcpVcsVGZRELLCn")}
	}
	// Feed rooms are normal group rooms, not DM message requests. Include
	// the login owner as a member so bridgev2 invites/joins them at creation
	// instead of leaving them as a pending invite named after the user.
	// Also list authors SEEN in this room (delivered at least once)
	// with their UserInfo: bridgev2's member sync pushes
	// ghost.UpdateInfo + profile reconciliation for listed members,
	// which writes real names/avatars into the room (IsFull=false,
	// so unlisted members are never kicked). The global user cache
	// also holds DM contacts — they must never join a feed roster.
	members := bridgev2.ChatMemberMap{}
	if tc.userLogin != nil {
		members.Set(bridgev2.ChatMember{
			EventSender: bridgev2.EventSender{IsFromMe: true},
			Membership:  event.MembershipJoin,
		})
	}
	seen := []string(nil)
	if fm != nil {
		// Snapshot under the lock: the poller mutates SeenAuthors
		// in place (recordSeenAuthorLocked) while holding it.
		withFeedVarsLock(&tc.feedVarsLock, func() { seen = append([]string(nil), fm.SeenAuthors...) })
	}
	blocked := map[string]bool{}
	if v := tc.feedVariables(portal); v != nil {
		for _, id := range v.BlockedUsers {
			blocked[id] = true
			// Block entries may be @screen_name handles (that is how
			// `feed set blocked_users @user` is typed): resolve them
			// against the warmed cache so the roster exclusion matches
			// the delivery filter, which compares numeric IDs.
			if strings.HasPrefix(id, "@") {
				if uid, _ := tc.lookupUserIDByScreenName(strings.TrimPrefix(id, "@")); uid != "" {
					blocked[uid] = true
				}
			}
		}
	}
	for _, authorID := range seen {
		if blocked[authorID] {
			continue // blocked authors never join the roster
		}
		u := tc.cachedUser(authorID)
		if u == nil || !hasXChatUserDisplayInfo(u) {
			continue
		}
		members.Set(bridgev2.ChatMember{
			EventSender: tc.MakeEventSender(authorID),
			UserInfo:    tc.connector.wrapUserInfo(tc.client, u),
			Membership:  event.MembershipJoin,
		})
	}
	return &bridgev2.ChatInfo{
		Name:           &name,
		Avatar:         xIcon,
		Topic:          &topic,
		Type:           &roomType,
		CanBackfill:    true,
		MessageRequest: ptr.Ptr(false),
		Members: &bridgev2.ChatMemberList{
			IsFull:           false,
			TotalMemberCount: len(members),
			MemberMap:        members,
		},
		UserLocal: &bridgev2.UserLocalPortalInfo{},
	}
}
