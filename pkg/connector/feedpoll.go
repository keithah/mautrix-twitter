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
// pollStopReason classifies why collectPollPages stopped, so the
// caller can persist resume state accurately instead of guessing from
// post counts (an empty capped scan is NOT caught up).
type pollStopReason int

const (
	stopCaughtUp pollStopReason = iota // reached the stop watermark
	stopExhausted                      // final page, no next cursor (timeline end / empty)
	stopCapMore                        // page cap hit with another page available
	stopError                          // fetch failed (posts collected so far still returned)
)

func pollStopCompleted(reason pollStopReason) bool {
	return reason == stopCaughtUp || reason == stopExhausted
}

func collectPollPages(fetch pollPageFetcher, watermark string, maxPages int, startCursors ...string) ([]*feed.Post, string, pollStopReason) {
	if maxPages <= 0 {
		maxPages = 1
	}
	var posts []*feed.Post
	bottom := ""
	cursor := ""
	if len(startCursors) > 0 {
		cursor = startCursors[0]
	}
	reason := stopExhausted
	for i := 0; i < maxPages; i++ {
		page, err := fetch(cursor)
		if err != nil {
			feed.SortByTime(posts)
			return posts, bottom, stopError
		}
		if page == nil {
			reason = stopExhausted
			break
		}
		posts = append(posts, page.Posts...)
		if page.BottomCursor != "" {
			bottom = page.BottomCursor
		}
		// Caught up if this page already reaches the watermark.
		if watermark != "" {
			reached := false
			for _, p := range page.Posts {
				if compareTweetIDs(p.ID, watermark) <= 0 {
					reached = true
					break
				}
			}
			if reached {
				reason = stopCaughtUp
				break
			}
		}
		if page.BottomCursor == "" || page.BottomCursor == cursor {
			// No (new) cursor: timeline exhausted at this page, or
			// the server repeated a cursor. Either way resuming from
			// here would re-fetch this same page forever.
			if page.BottomCursor == "" {
				reason = stopExhausted
			} else {
				reason = stopExhausted
			}
			break
		}
		if i == maxPages-1 {
			reason = stopCapMore
			break
		}
		cursor = page.BottomCursor
	}
	feed.SortByTime(posts)
	return posts, bottom, reason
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
func collectPollPagesFrom(fetch pollPageFetcher, startCursor, watermark string, maxPages int) ([]*feed.Post, string, pollStopReason) {
	return collectPollPages(fetch, watermark, maxPages, startCursor)
}

// newestSuccessfulID returns the newest post ID that converted
// successfully, never regressing below current (a backward scroll page
// or a failed newest post must not move the watermark). Posts are
// newest-first or oldest-first depending on caller; compares by ID.
// commitWatermark advances fm.LastTweetID to candidate under the
// given locker (tc.feedVarsLock in both call paths). Compare+assign
// is atomic w.r.t. the callback and live-poll paths, so neither can
// roll the other back. Monotonic: never regresses.
func commitWatermark(locker interface {
	Lock()
	Unlock()
}, fm *FeedPortalMetadata, candidate string) bool {
	if fm == nil || candidate == "" {
		return false
	}
	locker.Lock()
	defer locker.Unlock()
	if compareTweetIDs(candidate, fm.LastTweetID) > 0 {
		fm.LastTweetID = candidate
		return true
	}
	return false
}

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

// connectorFeedPollDefaultSecs mirrors feedPollInterval's config
// fallback without touching portal variables (safe under feedVarsLock).
func connectorFeedPollDefaultSecs(configSecs int) int {
	if !validPollIntervalSecs(configSecs) {
		return int(defaultFeedPollInterval.Seconds())
	}
	return configSecs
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
	done := make(chan struct{})
	tc.feedPollLock.Lock()
	old := tc.feedPollCancel
	oldDone := tc.feedPollDone
	tc.feedPollCancel = cancel
	tc.feedPollDone = done
	tc.feedPollLock.Unlock()
	if old != nil {
		old()
	}
	if oldDone != nil {
		<-oldDone
	}
	go func() {
		defer close(done)
		tc.feedPollLoop(pollCtx)
	}()
}

func (tc *TwitterClient) stopFeedPoller() {
	tc.feedPollLock.Lock()
	cancel := tc.feedPollCancel
	done := tc.feedPollDone
	tc.feedPollCancel = nil
	tc.feedPollDone = nil
	tc.feedPollLock.Unlock()
	if cancel != nil {
		cancel()
	}
	// Wait for the loop to actually exit: cancel alone doesn't stop an
	// in-flight poll from fetching/converting/queueing. After this
	// returns, no poll goroutine for the stopped generation can queue.
	if done != nil {
		<-done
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
	// Breakout replay: if a previous poll missed breakout delivery
	// (lookup failure / roomless), its checkpoint range may already
	// be below the live watermark, where head pages never reach.
	// Fetch that range first (from the saved cursor toward below
	// FromID) and remember it for breakout-only delivery below --
	// before the checkpoint can be cleared. Home already has these
	// posts; bridgev2 dedup makes any overlap a no-op.
	var replayPosts []*feed.Post
	if fm0 := feedMetaOf(home); fm0 != nil && fm0.BreakoutCheckpoint != nil && fm0.BreakoutCheckpoint.needsReplay() {
		cp := fm0.BreakoutCheckpoint
		// Stop watermark: the post just below the range. Using FromID
		// itself as stop means the collector stops once a page contains
		// FromID (already-delivered territory) -- correct coverage.
		replay, _, _ := collectPollPagesFrom(func(cursor string) (*feed.Page, error) {
			return tc.fetchTimelinePage(ctx, 50, cursor)
		}, cp.Cursor, cp.FromID, maxPollCatchupPages)
		for _, rp := range replay {
			if compareTweetIDs(rp.ID, cp.FromID) >= 0 && compareTweetIDs(rp.ID, cp.ToID) <= 0 {
				replayPosts = append(replayPosts, rp)
			}
		}
		if len(replayPosts) > 0 {
			tc.cacheFeedAuthors(replayPosts)
		}
	}
	posts, bottomCursor, stopReason := collectPollPagesFrom(func(cursor string) (*feed.Page, error) {
		return tc.fetchTimelinePage(ctx, 50, cursor)
	}, startCursor, stopBefore, maxPollCatchupPages)
	var fetchErr error
	if stopReason == stopError {
		fetchErr = fmt.Errorf("timeline catch-up fetch failed")
	}
	completed := pollStopCompleted(stopReason)
	if stopBefore == "" {
		// No watermark yet (first seed): a non-empty scan is complete
		// by definition; an empty capped scan still keeps its cursor.
		completed = stopReason != stopCapMore && stopReason != stopError
	}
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

	if skipBreakouts {
		// Record the missed range + resume cursor so a later healthy
		// poll replays it to breakouts even after home advanced past
		// it. The range is only cleared after replay delivery (below).
		if fm := feedMetaOf(home); fm != nil && len(posts) > 0 {
			oldest, newest := posts[0].ID, posts[len(posts)-1].ID
			cp := fm.BreakoutCheckpoint
			if cp == nil {
				cp = &BreakoutCheckpoint{FromID: oldest}
				fm.BreakoutCheckpoint = cp
			}
			if compareTweetIDs(oldest, cp.FromID) < 0 {
				cp.FromID = oldest
			}
			if compareTweetIDs(newest, cp.ToID) > 0 {
				cp.ToID = newest
			}
			if page.BottomCursor != "" {
				cp.Cursor = page.BottomCursor
			}
			_ = home.Save(ctx)
		}
	}
	homeVars := tc.feedVariables(home)
	for _, post := range page.Posts {
		tc.deliverFeedPost(ctx, home, post, homeVars.Filter([]*feed.Post{post}), seed, pendingCursor != "", stopBefore)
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
				bStop := stopBefore
				resumedBP := pendingCursor != ""
				if bm2 := feedMetaOf(bp); bm2 != nil && bm2.BreakoutCheckpoint != nil && bm2.BreakoutCheckpoint.FromID != "" {
					// Deliver against this breakout's own missed-range
					// lower boundary, not home's live watermark.
					bStop = bm2.BreakoutCheckpoint.FromID
					resumedBP = true
				}
				tc.deliverFeedPost(ctx, bp, post, tc.feedVariables(bp).Filter([]*feed.Post{post}), seed, resumedBP, bStop)
			}
		}
	}

	// Replay missed breakout range (breakouts only; home has these).
	if !skipBreakouts && len(replayPosts) > 0 {
		for _, post := range replayPosts {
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
					tc.deliverFeedPost(ctx, bp, post, tc.feedVariables(bp).Filter([]*feed.Post{post}), seed, true, "")
				}
			}
			if fmR := feedMetaOf(home); fmR != nil && fmR.BreakoutCheckpoint != nil {
				fmR.BreakoutCheckpoint.markDelivered(post.ID)
			}
		}
		_ = home.Save(ctx)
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
		if completed {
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
		if !skipBreakouts && fm.BreakoutCheckpoint != nil && !fm.BreakoutCheckpoint.needsReplay() {
			// Replay covered the missed range (or there was none):
			// only now is it safe to clear the checkpoint.
			fm.BreakoutCheckpoint = nil
			changed = true
		}
		if fetchErr == nil && !skipBreakouts && fm.LastError != "" {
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
// deliverGuardBlocks reports whether the live delivery guard drops a
// post. Head polls check the live watermark. Resumed-gap polls check
// the ORIGINAL stop watermark -- including when it is empty (a capped
// first-seed poll): an empty saved stop means "no lower boundary yet",
// so gap posts must flow even though the live watermark advanced.
func deliverGuardBlocks(postID, live string, resumed bool, stopBefore string) bool {
	if resumed {
		if stopBefore == "" {
			return false
		}
		return compareTweetIDs(postID, stopBefore) <= 0
	}
	if live == "" {
		return false
	}
	return compareTweetIDs(postID, live) <= 0
}

func (tc *TwitterClient) deliverFeedPost(ctx context.Context, portal *bridgev2.Portal, post *feed.Post, filtered []*feed.Post, seed, resumed bool, stopBefore string) {
	if len(filtered) == 0 {
		return
	}
	fm := feedMetaOf(portal)
	// Resumed-gap delivery: posts belong to an older gap whose live
	// watermark already advanced past them. Checking against the live
	// watermark would discard every one. Check against the ORIGINAL
	// stop watermark instead; bridgev2's (receiver, scoped-ID) dedup
	// makes re-delivery of already-sent posts a no-op. The live
	// watermark stays monotonic and is only advanced below.
	live := ""
	if fm != nil {
		live = fm.LastTweetID
	}
	if fm != nil && !seed && deliverGuardBlocks(post.ID, live, resumed, stopBefore) {
		return
	}
	converted, err := tc.convertFeedPost(ctx, portal, tc.feedIntent(), post)
	if err != nil {
		zerolog.Ctx(ctx).Error().Err(err).Str("tweet_id", post.ID).Msg("Failed to convert feed post for poll delivery; watermark will advance past it this poll -- scroll-back can recover it, see BreakoutCheckpoint note")
		// Retry path: the next poll's catch-up starts from the previous
		// watermark, so a post AT the watermark is re-fetched and
		// re-delivered (dedup by scoped ID). Posts strictly below an
		// advanced watermark rely on scroll-back. Recording a pending
		// stop here instead would restart-loop on a poison conversion.
		return
	}
	res := tc.userLogin.QueueRemoteEvent(&simplevent.PreConvertedMessage{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventMessage,
			PortalKey: portal.PortalKey,
			Sender:    tc.feedEventSender(post),
			Timestamp: post.CreatedAt,
		},
		Data: converted,
		ID:   feedMessageID(string(portal.PortalKey.ID), post.ID),
	})
	// Advance only on queue acceptance. NOTE: bridgev2 exposes no
	// per-event send acknowledgment for queued remote events, so a
	// later async Matrix send failure cannot be detected here; the
	// watermark therefore also advances across intentionally filtered
	// posts (by design, in Filter) and queue-accepted posts. A hard
	// async failure remains visible in bridge logs, and scroll-back
	// refetch dedups by scoped ID if the post is ever re-fetched.
	if !res.Success {
		// Synchronous queue rejection: do NOT advance the watermark
		// past this post. Record it as the pending retry boundary so
		// the next poll resumes at/below it (resumed-gap delivery uses
		// the original stop). A permanently poison event would loop
		// once per poll interval with loud logs -- bounded and visible,
		// and stopping the whole feed behind it would be worse.
		zerolog.Ctx(ctx).Error().Str("tweet_id", post.ID).Msg("Feed post queue rejected by bridgev2 (synchronous reject); not advancing watermark, will retry next poll")
		tc.recordFeedConversionFailure(ctx, portal, post.ID)
		return
	}
	if fm != nil && commitWatermark(&tc.feedVarsLock, fm, post.ID) {
		_ = portal.Save(ctx)
	}
}

// recordFeedConversionFailure persists the lowest failed post ID as
// the portal's pending stop boundary, so the next poll resumes at or
// below it instead of skipping past it via the live watermark.
func (tc *TwitterClient) recordFeedConversionFailure(ctx context.Context, portal *bridgev2.Portal, postID string) {
	fm := feedMetaOf(portal)
	if fm == nil {
		return
	}
	if fm.PendingStopBefore == "" || compareTweetIDs(postID, fm.PendingStopBefore) < 0 {
		fm.PendingStopBefore = postID
	}
	_ = portal.Save(ctx)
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
	tc.startFeedPoller(tc.connector.br.BackgroundCtx)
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

// resolveFeedBreakoutPortal finds a breakout portal by author handle
// (@user), numeric author ID, or raw portal key fragment.
func (tc *TwitterClient) resolveFeedBreakoutPortal(ctx context.Context, sel string) (*bridgev2.Portal, error) {
	portals, err := tc.feedBreakoutPortals(ctx)
	if err != nil {
		return nil, err
	}
	s := strings.TrimPrefix(sel, "@")
	if !isAllDigits(s) {
		// Handle selector (--room @alice): resolve to the numeric
		// author ID first (same path feed breakout uses); numeric
		// selectors skip the lookup entirely.
		if authorID, _, rerr := tc.resolveFeedAuthor(ctx, s); rerr == nil && authorID != "" {
			s = authorID
		}
	}
	for _, bp := range portals {
		bm := feedMetaOf(bp)
		if bm == nil {
			continue
		}
		if strings.EqualFold(bm.AuthorID, s) || strings.EqualFold(string(bp.PortalKey.ID), feedPortalPrefixAuthor+s) {
			return bp, nil
		}
	}
	return nil, fmt.Errorf("no breakout room for %q (match by author user ID, e.g. --room 12345)", sel)
}

func replyFeedSet(ce *commands.Event, tc *TwitterClient) {
	if len(ce.Args) < 3 {
		ce.Reply("Usage: `feed set [--room @user|home] <key> <value>`. Keys: `blocked_users`, `blocked_keywords`, `include_replies`, `include_reposts`, `only_followed`, `poll_interval`.")
		return
	}
	args := ce.Args
	roomSel := ""
	if args[1] == "--room" && len(args) >= 5 {
		roomSel, args = strings.ToLower(args[2]), append([]string{args[0]}, args[3:]...)
	}
	key, value := strings.ToLower(args[1]), strings.Join(args[2:], " ")
	home, err := tc.ensureFeedPortal(ce.Ctx, tc.feedHomePortalKey(), "home", "")
	if roomSel != "" && roomSel != "home" {
		home, err = tc.resolveFeedBreakoutPortal(ce.Ctx, roomSel)
		if err != nil {
			ce.Reply("Breakout room %q not found: %v", roomSel, err)
			return
		}
	}
	if err != nil {
		ce.Reply("Feed home portal unavailable: %v", err)
		return
	}
	fm := feedMetaOf(home)
	if fm == nil {
		ce.Reply("Feed portal metadata missing.")
		return
	}
	tc.feedVarsLock.Lock()
	defer tc.feedVarsLock.Unlock()
	if fm.Variables == nil {
		fm.Variables = &feed.Variables{}
	}
	v := fm.Variables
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
		if home.PortalKey != tc.feedHomePortalKey() {
			ce.Reply("`poll_interval` is login-wide and read from the home room only. Use `feed set poll_interval <secs>` (no --room) or `--room home`.")
			return
		}
		var secs int
		if _, serr := fmt.Sscanf(value, "%d", &secs); serr != nil || !validPollIntervalSecs(secs) {
			ce.Reply("`poll_interval` expects a positive number of seconds (max %d).", maxPollIntervalSecs)
			return
		}
		v.PollIntervalSecs = secs
		// Do NOT call feedPollInterval() here: it re-enters feedVariables
		// and would deadlock on feedVarsLock (held above). Report the
		// saved value and the connector default computed lock-free.
		ce.Reply("Poll interval set to %ds (applies on next poller restart/reconnect; connector config default is %ds).", secs, connectorFeedPollDefaultSecs(tc.connector.Config.Feed.PollIntervalSecs))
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
