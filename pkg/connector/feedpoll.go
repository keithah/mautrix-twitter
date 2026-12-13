// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Feed polling and management commands for the X connector.
//
// The poller is per-login: it fetches the home timeline once and delivers
// new posts to the home room plus any matching breakout rooms. Failures
// degrade to "feed paused + logged" and never touch DMs.
package connector

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"go.mau.fi/mautrix-twitter/pkg/feed"
)

const defaultFeedPollInterval = 120 * time.Second

// maxPollCatchupPages bounds one poll's catch-up fetches. The home
// timeline rarely gaps by more than a page between 120s polls; the cap
// stops a pathological gap (long outage) from turning one poll into a
// burst. Leftover gap is recovered by the next polls / scroll backfill.
const maxPollCatchupPages = 3

type pollPageFetcher func(cursor string) (*feed.Page, error)

// collectPollPages fetches the newest timeline page, then follows the
// bottom cursor while the fetched page's oldest post is still newer
// than watermark (previous poll's LastTweetID): posts older than the
// watermark were already delivered, so reaching them means caught up.
// Returns posts sorted oldest-first across all fetched pages (delivery
// order matters: the watermark guard would otherwise discard older
// catch-up posts delivered after newer ones), plus the last bottom
// cursor seen. A page with no deliverable posts (e.g. all promoted)
// but an advancing cursor is followed, not discarded. A fetch error
// returns what was collected so far (still sorted) with the error.
func collectPollPages(fetch pollPageFetcher, watermark string, maxPages int, startCursors ...string) ([]*feed.Post, string, error) {
	if maxPages <= 0 {
		maxPages = 1
	}
	var posts []*feed.Post
	bottom := ""
	cursor := ""
	if len(startCursors) > 0 {
		cursor = startCursors[0]
	}
	for i := 0; i < maxPages; i++ {
		page, err := fetch(cursor)
		if err != nil {
			feed.SortByTime(posts)
			return posts, bottom, err
		}
		if page == nil {
			break
		}
		posts = append(posts, page.Posts...)
		if page.BottomCursor != "" {
			bottom = page.BottomCursor
		}
		// Caught up if this page already reaches the watermark, has no
		// cursor to continue with, or didn't advance the cursor.
		if watermark != "" {
			reached := false
			for _, p := range page.Posts {
				if compareTweetIDs(p.ID, watermark) <= 0 {
					reached = true
					break
				}
			}
			if reached {
				break
			}
		}
		if page.BottomCursor == "" || page.BottomCursor == cursor {
			break
		}
		cursor = page.BottomCursor
	}
	feed.SortByTime(posts)
	return posts, bottom, nil
}

// pageReachesWatermark reports whether posts contain any post at or
// below watermark (caught up: older posts were already delivered).
func pageReachesWatermark(posts []*feed.Post, watermark string) bool {
	if watermark == "" {
		return true
	}
	for _, p := range posts {
		if p != nil && compareTweetIDs(p.ID, watermark) <= 0 {
			return true
		}
	}
	return false
}

// collectPollPagesFrom is collectPollPages with an explicit start
// cursor (resume) — see collectPollPages.
func collectPollPagesFrom(fetch pollPageFetcher, startCursor, watermark string, maxPages int) ([]*feed.Post, string, error) {
	return collectPollPages(fetch, watermark, maxPages, startCursor)
}

// newestSuccessfulID returns the newest post ID that converted
// successfully, never regressing below current (a backward scroll page
// or a failed newest post must not move the watermark). Posts are
// newest-first or oldest-first depending on caller; compares by ID.
func newestSuccessfulID(posts []*feed.Post, succeeded map[string]bool, current string) string {
	best := current
	for _, p := range posts {
		if p == nil || !succeeded[p.ID] {
			continue
		}
		if best == "" || compareTweetIDs(p.ID, best) > 0 {
			best = p.ID
		}
	}
	return best
}

func (tc *TwitterConnector) feedEnabled() bool {
	return tc.Config.Feed.Enabled
}

// feedPollIntervalSecsBounds: values that overflow time.Duration when
// converted to nanoseconds panic time.NewTicker. Valid range is
// [1, maxPollIntervalSecs]; 0 means "use connector default".
const maxPollIntervalSecs = int(^uint64(0) >> 33) // ~2^31 seconds ≈ 68y, safely inside int64 ns

func validPollIntervalSecs(secs int) bool {
	return secs >= 1 && secs <= maxPollIntervalSecs
}

func (tc *TwitterClient) feedPollInterval() time.Duration {
	// Saved per-login override (`feed set poll_interval`) wins over the
	// connector config; zero/invalid means "use connector default, then 120s".
	if tc != nil && tc.userLogin != nil {
		if home, err := tc.connector.br.GetExistingPortalByKey(context.Background(), tc.feedHomePortalKey()); err == nil && home != nil {
			if v := tc.feedVariables(home); v != nil && validPollIntervalSecs(v.PollIntervalSecs) {
				return time.Duration(v.PollIntervalSecs) * time.Second
			}
		}
	}
	secs := tc.connector.Config.Feed.PollIntervalSecs
	if !validPollIntervalSecs(secs) {
		return defaultFeedPollInterval
	}
	return time.Duration(secs) * time.Second
}

// startFeedPoller launches the per-login poll loop. Safe to call repeatedly;
// a replacement Connect cancels the previous loop via stopFeedPoller.
// The cancel swap is atomic under feedPollLock: holding the lock across
// stop+store prevents two concurrent starts from each stopping the same
// old loop and leaving one untracked loop running.
func (tc *TwitterClient) startFeedPoller(ctx context.Context) {
	if !tc.connector.feedEnabled() || tc.client == nil {
		return
	}
	pollCtx, cancel := context.WithCancel(ctx)
	tc.feedPollLock.Lock()
	old := tc.feedPollCancel
	tc.feedPollCancel = cancel
	tc.feedPollLock.Unlock()
	if old != nil {
		old()
	}
	go tc.feedPollLoop(pollCtx)
}

func (tc *TwitterClient) stopFeedPoller() {
	tc.feedPollLock.Lock()
	cancel := tc.feedPollCancel
	tc.feedPollCancel = nil
	tc.feedPollLock.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (tc *TwitterClient) feedPollLoop(ctx context.Context) {
	// Seed immediately so the room exists and has recent posts, then poll.
	tc.feedPollOnce(ctx, true)
	ticker := time.NewTicker(tc.feedPollInterval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tc.feedPollOnce(ctx, false)
		}
	}
}

// feedPollOnce fetches one timeline page and delivers posts newer than each
// portal's watermark. seed=true also delivers when no watermark exists yet
// (first run) and creates the home portal.
func (tc *TwitterClient) feedPollOnce(ctx context.Context, seed bool) {
	if ctx.Err() != nil {
		return
	}
	log := zerolog.Ctx(ctx).With().Str("feed_poll", "true").Logger()

	home, err := tc.ensureFeedPortal(ctx, tc.feedHomePortalKey(), "home", "")
	if err != nil {
		log.Err(err).Msg("Failed to ensure feed home portal")
		return
	}

	// Queue a chat resync so the room is created/named on first sight.
	tc.queueFeedChatInfo(ctx, home)

	// Fetch with catch-up: if more than one page of posts arrived since
	// the last poll, follow the bottom cursor until the previous
	// watermark is reached, so no posts are skipped by a short page.
	// On a fetch failure mid-catch-up, deliver what we have and keep the
	// bottom cursor so the next poll resumes instead of losing the gap.
	prevWatermark := ""
	pendingCursor, pendingStop := "", ""
	if fm := feedMetaOf(home); fm != nil {
		prevWatermark = fm.LastTweetID
		pendingCursor, pendingStop = fm.PendingCursor, fm.PendingStopBefore
	}
	// Resume an interrupted catch-up gap from its saved cursor toward
	// its original stopping watermark; otherwise start at the head and
	// stop at the previous watermark. Either way, an interrupted result
	// (fetch error or page cap before the stop watermark) is persisted
	// as pending state below instead of being lost.
	stopBefore := prevWatermark
	startCursor := ""
	if pendingCursor != "" {
		stopBefore = pendingStop
		startCursor = pendingCursor
	}
	posts, bottomCursor, fetchErr := collectPollPagesFrom(func(cursor string) (*feed.Page, error) {
		return tc.fetchTimelinePage(ctx, 50, cursor)
	}, startCursor, stopBefore, maxPollCatchupPages)
	caughtUp := fetchErr == nil && (stopBefore == "" || len(posts) == 0 || pageReachesWatermark(posts, stopBefore))
	if fetchErr != nil && len(posts) == 0 {
		log.Warn().Err(fetchErr).Msg("Feed poll fetch failed; feed paused this cycle")
		tc.noteFeedError(ctx, home, fetchErr)
		return
	}
	if fetchErr != nil {
		log.Warn().Err(fetchErr).Msg("Feed poll catch-up fetch failed mid-way; delivering collected posts, will resume next poll")
		tc.noteFeedError(ctx, home, fetchErr)
	}
	page := &feed.Page{Posts: posts, BottomCursor: bottomCursor}
	tc.cacheFeedAuthors(page.Posts)

	// Load breakout portals for this receiver. If the lookup fails,
	// deliver to home only WITHOUT advancing anything breakouts would
	// need: home's watermark advance is per-post in deliverFeedPost,
	// so skip breakout delivery this cycle and let the next poll's
	// catch-up (head page still contains the gap's posts while they
	// are recent) retry them. Roomless breakouts (room creation failed
	// earlier) are skipped entirely so their watermark stays put.
	breakouts, breakoutErr := tc.feedBreakoutPortals(ctx)
	skipBreakouts := false
	if breakoutErr != nil {
		log.Warn().Err(breakoutErr).Msg("Failed to load feed breakout portals; skipping breakout delivery this poll")
		tc.noteFeedError(ctx, home, breakoutErr)
		skipBreakouts = true
	}
	var readyBreakouts []*bridgev2.Portal
	for _, bp := range breakouts {
		if bp.MXID == "" {
			// Roomless (creation failed earlier): never deliver and
			// never advance its watermark past queued events bridgev2
			// would drop; it joins delivery once the room exists.
			continue
		}
		readyBreakouts = append(readyBreakouts, bp)
	}
	breakouts = readyBreakouts

	homeVars := tc.feedVariables(home)
	for _, post := range page.Posts {
		tc.deliverFeedPost(ctx, home, post, homeVars.Filter([]*feed.Post{post}), seed)
		if skipBreakouts {
			continue
		}
		for _, bp := range breakouts {
			bm := feedMetaOf(bp)
			if bm == nil || bm.AuthorID == "" {
				continue
			}
			eff := post
			if post.IsRepost && post.RepostOf != nil {
				eff = post.RepostOf
			}
			if eff.AuthorID == bm.AuthorID || post.AuthorID == bm.AuthorID {
				tc.deliverFeedPost(ctx, bp, post, tc.feedVariables(bp).Filter([]*feed.Post{post}), seed)
			}
		}
	}

	// Advance poll state other than the watermark (per-post watermark is
	// saved in deliverFeedPost only after successful queueing to a portal
	// that has a room). Persist or clear pending catch-up state: while a
	// gap is unfinished, the next poll resumes from bottomCursor toward
	// the ORIGINAL stop watermark (prevWatermark at gap start), so posts
	// in the gap are delivered oldest-first before newer head posts.
	fm := feedMetaOf(home)
	if fm != nil {
		changed := false
		if caughtUp {
			if fm.PendingCursor != "" || fm.PendingStopBefore != "" {
				fm.PendingCursor, fm.PendingStopBefore = "", ""
				changed = true
			}
		} else if page.BottomCursor != "" {
			if fm.PendingCursor != page.BottomCursor {
				fm.PendingCursor = page.BottomCursor
				changed = true
			}
			if fm.PendingStopBefore != stopBefore {
				fm.PendingStopBefore = stopBefore
				changed = true
			}
		}
		// NOTE: LastBottomCursor is deliberately NOT overwritten here.
		// It is only a seed for a cursorless first scroll-up; bridgev2's
		// backfill task carries the durable cursor after that. Writing
		// head-page cursors here would reset an in-progress scroll
		// position back to the head on the next poll. Scroll-back via
		// feedFetchMessages maintains it (in CompleteCallback).
		if fetchErr == nil && fm.LastError != "" {
			fm.LastError = ""
			changed = true
		}
		if changed {
			if err := home.Save(ctx); err != nil {
				log.Warn().Err(err).Msg("Failed to save feed poll state")
			}
		}
	}
}

func (tc *TwitterClient) queueFeedChatInfo(ctx context.Context, portal *bridgev2.Portal) {
	tc.userLogin.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatResync,
			PortalKey: portal.PortalKey,
			Timestamp: time.Now(),
		},
		GetChatInfoFunc: func(_ context.Context, p *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
			return tc.feedChatInfo(p), nil
		},
	})
}

func (tc *TwitterClient) feedBreakoutPortals(ctx context.Context) ([]*bridgev2.Portal, error) {
	portals, err := tc.connector.br.GetAllPortals(ctx)
	if err != nil {
		return nil, err
	}
	var out []*bridgev2.Portal
	for _, p := range portals {
		if p == nil || p.PortalKey.Receiver != tc.userLogin.ID {
			continue
		}
		if !strings.HasPrefix(string(p.PortalKey.ID), feedPortalPrefixAuthor) {
			continue
		}
		if feedMetaOf(p) != nil && feedMetaOf(p).Kind == "author" {
			out = append(out, p)
		}
	}
	return out, nil
}

// deliverFeedPost queues one post to a feed portal if it passes the given
// variables and is newer than the portal watermark (watermark check only
// for non-seed deliveries, so the seed page lands in breakouts too).
func (tc *TwitterClient) deliverFeedPost(ctx context.Context, portal *bridgev2.Portal, post *feed.Post, filtered []*feed.Post, seed bool) {
	if len(filtered) == 0 {
		return
	}
	fm := feedMetaOf(portal)
	if fm != nil && !seed && fm.LastTweetID != "" && !post.CreatedAt.After(feedPostTime(fm.LastTweetID, post)) {
		// Watermark is a tweet id; compare snowflake order instead.
		if compareTweetIDs(post.ID, fm.LastTweetID) <= 0 {
			return
		}
	}
	converted, err := tc.convertFeedPost(ctx, portal, tc.feedIntent(), post)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Str("tweet_id", post.ID).Msg("Failed to convert feed post for poll delivery")
		return
	}
	tc.userLogin.QueueRemoteEvent(&simplevent.PreConvertedMessage{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventMessage,
			PortalKey: portal.PortalKey,
			Sender:    tc.feedEventSender(post),
			Timestamp: post.CreatedAt,
		},
		Data: converted,
		ID:   feedMessageID(string(portal.PortalKey.ID), post.ID),
	})
	if fm != nil && compareTweetIDs(post.ID, fm.LastTweetID) > 0 {
		fm.LastTweetID = post.ID
		_ = portal.Save(ctx)
	}
}

func feedPostTime(id string, p *feed.Post) time.Time { return p.CreatedAt }

func compareTweetIDs(a, b string) int {
	return strings.Compare(padTweetID(a), padTweetID(b))
}

func padTweetID(id string) string {
	if len(id) >= 20 {
		return id
	}
	return strings.Repeat("0", 20-len(id)) + id
}

// --- Management commands -------------------------------------------------

// registerFeedCommands adds the `feed` command group. Called from
// TwitterConnector.Init when feeds are enabled.
func (tc *TwitterConnector) registerFeedCommands() {
	processor, ok := tc.br.Commands.(*commands.Processor)
	if !ok {
		return
	}
	processor.AddHandlers(cmdFeed)
}

var cmdFeed = &commands.FullHandler{
	Func:    fnFeed,
	Name:    "feed",
	Aliases: []string{"feeds"},
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionGeneral,
		Description: "Manage the X home-timeline feed rooms. Subcommands: `feed` (status), `feed enable`, `feed disable`, `feed breakout @user`, `feed set <key> <value>`, `feed vars`.",
		Args:        "[status|enable|disable|breakout|set|vars] ...",
	},
	RequiresLogin: true,
}

func feedClient(ce *commands.Event) (*TwitterClient, bool) {
	login := ce.User.GetDefaultLogin()
	if login == nil {
		ce.Reply("No X login found.")
		return nil, false
	}
	client, ok := login.Client.(*TwitterClient)
	if !ok {
		ce.Reply("That login is not an X login.")
		return nil, false
	}
	return client, true
}

func fnFeed(ce *commands.Event) {
	tc, ok := feedClient(ce)
	if !ok {
		return
	}
	sub := ""
	if len(ce.Args) > 0 {
		sub = strings.ToLower(ce.Args[0])
	}
	switch sub {
	case "", "status":
		replyFeedStatus(ce, tc)
	case "enable":
		replyFeedEnable(ce, tc)
	case "disable":
		tc.stopFeedPoller()
		ce.Reply("Feed poller stopped for this login. Reconnect to restart, or use `feed enable` after reconnecting.")
	case "breakout":
		replyFeedBreakout(ce, tc)
	case "set":
		replyFeedSet(ce, tc)
	case "vars":
		replyFeedVars(ce, tc)
	default:
		ce.Reply("Usage: `feed [status|enable|disable|breakout @user|set <key> <value>|vars]`")
	}
}

func replyFeedStatus(ce *commands.Event, tc *TwitterClient) {
	if !tc.connector.feedEnabled() {
		ce.Reply("Feed is disabled in config (`feed.enabled`). Enable it and restart the bridge to use `feed` commands.")
		return
	}
	home, err := tc.ensureFeedPortal(ce.Ctx, tc.feedHomePortalKey(), "home", "")
	if err != nil {
		ce.Reply("Feed home portal unavailable: %v", err)
		return
	}
	fm := feedMetaOf(home)
	breakouts, _ := tc.feedBreakoutPortals(ce.Ctx)
	var b strings.Builder
	b.WriteString("**X feed status**\n\n")
	b.WriteString(fmt.Sprintf("* Home room: `%s`\n", home.PortalKey.ID))
	if fm != nil {
		b.WriteString(fmt.Sprintf("* Last tweet: `%s`\n", emptyDash(fm.LastTweetID)))
		if fm.LastError != "" {
			b.WriteString(fmt.Sprintf("* Last error: %s\n", fm.LastError))
		}
	}
	b.WriteString(fmt.Sprintf("* Breakout rooms: %d\n", len(breakouts)))
	for _, bp := range breakouts {
		if bm := feedMetaOf(bp); bm != nil {
			b.WriteString(fmt.Sprintf("  * `%s` (author `%s`)\n", bp.PortalKey.ID, bm.AuthorID))
		}
	}
	// Live followed/suggested split from one timeline fetch.
	if page, ferr := tc.fetchTimelinePage(ce.Ctx, 50, ""); ferr == nil && page != nil {
		fol, sug, unk := 0, 0, 0
		for _, p := range page.Posts {
			eff := p.EffectiveAuthor()
			switch {
			case eff == nil || eff.AuthorFollowing == nil:
				unk++
			case *eff.AuthorFollowing:
				fol++
			default:
				sug++
			}
		}
		b.WriteString(fmt.Sprintf("* Last page mix: %d followed, %d suggested (not followed), %d unknown\n", fol, sug, unk))
		if v := tc.feedVariables(home); v != nil && v.OnlyFollowed != nil && *v.OnlyFollowed {
			b.WriteString("* only_followed is ON — suggested posts are being dropped\n")
		}
	}
	ce.Reply(b.String())
}

func replyFeedEnable(ce *commands.Event, tc *TwitterClient) {
	if !tc.connector.feedEnabled() {
		ce.Reply("Feed is disabled in config (`feed.enabled`). Set it to true and restart the bridge.")
		return
	}
	tc.startFeedPoller(ce.Ctx)
	ce.Reply("Feed poller started. The **X Home** room will appear shortly.")
}

func replyFeedBreakout(ce *commands.Event, tc *TwitterClient) {
	if len(ce.Args) < 2 {
		ce.Reply("Usage: `feed breakout @screen_name` or `feed breakout <numeric_user_id>`")
		return
	}
	authorID, screenName, err := tc.resolveFeedAuthor(ce.Ctx, strings.TrimSpace(ce.Args[1]))
	if err != nil {
		ce.Reply("%v", err)
		return
	}
	portal, err := tc.ensureFeedPortal(ce.Ctx, tc.feedAuthorPortalKey(authorID), "author", authorID)
	if err != nil {
		ce.Reply("Could not create breakout room: %v", err)
		return
	}
	// Seed the breakout room name with the screen name if known.
	if screenName != "" {
		if fm := feedMetaOf(portal); fm != nil {
			fm.AuthorID = authorID
		}
	}
	tc.queueFeedChatInfo(ce.Ctx, portal)
	ce.Reply("Breakout room created for **@%s** (`%s`). Posts by this author will appear here as well as in X Home.", screenNameOrID(screenName, authorID), portal.PortalKey.ID)
}

// resolveFeedAuthor accepts @screen_name or a numeric id. Screen names are
// resolved against the user cache first, then via a timeline fetch if needed.
func (tc *TwitterClient) resolveFeedAuthor(ctx context.Context, arg string) (authorID, screenName string, err error) {
	arg = strings.TrimSpace(strings.TrimPrefix(arg, "@"))
	if arg == "" {
		return "", "", fmt.Errorf("empty author")
	}
	// Numeric id?
	if isAllDigits(arg) {
		return arg, tc.screenNameForID(arg), nil
	}
	// Cache lookup by screen name.
	tc.userCacheLock.RLock()
	for id, u := range tc.userCache {
		if u != nil && strings.EqualFold(u.ScreenName, arg) {
			tc.userCacheLock.RUnlock()
			return id, u.ScreenName, nil
		}
	}
	tc.userCacheLock.RUnlock()
	// Fall back to a timeline page scan.
	page, ferr := tc.fetchTimelinePage(ctx, 50, "")
	if ferr != nil {
		return "", "", fmt.Errorf("could not resolve @%s (not in cache and timeline fetch failed: %v)", arg, ferr)
	}
	tc.cacheFeedAuthors(page.Posts)
	for id, u := range feed.AuthorUsers(page.Posts) {
		if u != nil && strings.EqualFold(u.ScreenName, arg) {
			return id, u.ScreenName, nil
		}
	}
	return "", "", fmt.Errorf("could not resolve @%s — they may not have posted to your home timeline recently. Use their numeric user id instead.", arg)
}

func (tc *TwitterClient) screenNameForID(id string) string {
	tc.userCacheLock.RLock()
	defer tc.userCacheLock.RUnlock()
	if u := tc.userCache[id]; u != nil {
		return u.ScreenName
	}
	return ""
}

func isAllDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0
}

func screenNameOrID(screenName, id string) string {
	if screenName != "" {
		return screenName
	}
	return id
}

func replyFeedSet(ce *commands.Event, tc *TwitterClient) {
	if len(ce.Args) < 3 {
		ce.Reply("Usage: `feed set <key> <value>`. Keys: `blocked_users`, `blocked_keywords`, `include_replies`, `include_reposts`, `only_followed`, `poll_interval`.")
		return
	}
	key, value := strings.ToLower(ce.Args[1]), strings.Join(ce.Args[2:], " ")
	home, err := tc.ensureFeedPortal(ce.Ctx, tc.feedHomePortalKey(), "home", "")
	if err != nil {
		ce.Reply("Feed home portal unavailable: %v", err)
		return
	}
	fm := feedMetaOf(home)
	if fm == nil {
		ce.Reply("Feed portal metadata missing.")
		return
	}
	if fm.Variables == nil {
		fm.Variables = &feed.Variables{}
	}
	v := fm.Variables
	tc.feedVarsLock.Lock()
	defer tc.feedVarsLock.Unlock()
	switch key {
	case "blocked_users":
		v.BlockedUsers = splitCSV(value)
	case "blocked_keywords":
		v.BlockedKeywords = splitCSV(value)
	case "include_replies":
		b, perr := parseBool(value)
		if perr != nil {
			ce.Reply("`include_replies` expects true/false.")
			return
		}
		v.IncludeReplies = &b
	case "include_reposts":
		b, perr := parseBool(value)
		if perr != nil {
			ce.Reply("`include_reposts` expects true/false.")
			return
		}
		v.IncludeReposts = &b
	case "only_followed":
		b, perr := parseBool(value)
		if perr != nil {
			ce.Reply("`only_followed` expects true/false.")
			return
		}
		v.OnlyFollowed = &b
	case "poll_interval", "poll_interval_secs":
		var secs int
		if _, serr := fmt.Sscanf(value, "%d", &secs); serr != nil || !validPollIntervalSecs(secs) {
			ce.Reply("`poll_interval` expects a positive number of seconds (max %d).", maxPollIntervalSecs)
			return
		}
		v.PollIntervalSecs = secs
		ce.Reply("Poll interval set to %ds (applies on next poller restart/reconnect; config default is %ds).", secs, int(tc.feedPollInterval().Seconds()))
		if err := home.Save(ce.Ctx); err != nil {
			ce.Reply("Saved in memory but failed to persist: %v", err)
			return
		}
		return
	default:
		ce.Reply("Unknown key `%s`. Keys: blocked_users, blocked_keywords, include_replies, include_reposts, only_followed, poll_interval.", key)
		return
	}
	if err := home.Save(ce.Ctx); err != nil {
		ce.Reply("Failed to save feed variables: %v", err)
		return
	}
	ce.Reply("Feed variable `%s` updated. It applies to new posts and scroll-backfill from now on.", key)
}

func replyFeedVars(ce *commands.Event, tc *TwitterClient) {
	home, err := tc.ensureFeedPortal(ce.Ctx, tc.feedHomePortalKey(), "home", "")
	if err != nil {
		ce.Reply("Feed home portal unavailable: %v", err)
		return
	}
	v := tc.feedVariables(home)
	var b strings.Builder
	b.WriteString("**X Home room variables**\n\n")
	b.WriteString(fmt.Sprintf("* blocked_users: `%s`\n", joinOrDash(v.BlockedUsers)))
	b.WriteString(fmt.Sprintf("* blocked_keywords: `%s`\n", joinOrDash(v.BlockedKeywords)))
	b.WriteString(fmt.Sprintf("* include_replies: `%s`\n", boolPtrStr(v.IncludeReplies, "true (default)")))
	b.WriteString(fmt.Sprintf("* include_reposts: `%s`\n", boolPtrStr(v.IncludeReposts, "true (default)")))
	b.WriteString(fmt.Sprintf("* only_followed: `%s`\n", boolPtrStr(v.OnlyFollowed, "false (default; suggested authors included)")))
	b.WriteString(fmt.Sprintf("* poll_interval_secs: `%s`\n", intOrDash(v.PollIntervalSecs)))
	ce.Reply(b.String())
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func parseBool(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "yes", "on", "1":
		return true, nil
	case "false", "no", "off", "0":
		return false, nil
	default:
		return false, fmt.Errorf("not a bool: %q", s)
	}
}

func emptyDash(s string) string {
	if s == "" {
		return "(none yet)"
	}
	return s
}

func joinOrDash(items []string) string {
	if len(items) == 0 {
		return "(none)"
	}
	return strings.Join(items, ", ")
}

func boolPtrStr(b *bool, def string) string {
	if b == nil {
		return def
	}
	return fmt.Sprintf("%t", *b)
}

func intOrDash(n int) string {
	if n == 0 {
		return "(config default)"
	}
	return fmt.Sprintf("%d", n)
}

var _ = ptr.Ptr[bool]
