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
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/networkid"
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
	stopCaughtUp       pollStopReason = iota // reached the stop watermark
	stopExhausted                            // final page, no next cursor (timeline end / empty)
	stopCapMore                              // page cap hit with another page available
	stopError                                // fetch failed (posts collected so far still returned)
	stopRepeatedCursor                       // bottom cursor repeated: no progress, NOT exhausted
)

func pollStopCompleted(reason pollStopReason) bool {
	return reason == stopCaughtUp || reason == stopExhausted
}

// catchupPending reports whether a saved catch-up gap is active:
// legacy cursor/stop fields, or the explicit active marker (which
// covers the capped first-seed case where both fields are empty).
func catchupPending(cursor, stop string, active bool) bool {
	return active || cursor != "" || stop != ""
}

// pageCoversWatermark reports whether ordinary (non-bundled) posts
// prove a scan reached the watermark. Bundled thread items are
// excluded: an older bundled root proves nothing about coverage.
func pageCoversWatermark(posts []*feed.Post, watermark string) bool {
	if watermark == "" {
		return false
	}
	for _, p := range posts {
		if p != nil && !p.InThreadModule && compareTweetIDs(p.ID, watermark) <= 0 {
			return true
		}
	}
	return false
}

// collectResult bundles a collector scan: posts (oldest-first), the
// last bottom cursor, the stop reason, the cursor that fetched the
// FIRST collected page (replay origin), and the original fetch error
// (preserved verbatim for feed status diagnostics).
type collectResult struct {
	Posts        []*feed.Post
	BottomCursor string
	OriginCursor string
	// PageOrigins maps each collected post ID to the cursor that
	// fetched its page (retry origins must resume from a page that
	// can contain the rejected post).
	PageOrigins map[string]string
	Reason      pollStopReason
	FetchErr    error
}

func originForPost(res collectResult, _ []*feed.Post, post *feed.Post) string {
	if post == nil {
		return res.OriginCursor
	}
	if res.PageOrigins != nil {
		if origin, ok := res.PageOrigins[post.ID]; ok {
			return origin
		}
	}
	return res.OriginCursor
}

func collectPollPages(fetch pollPageFetcher, watermark string, maxPages int, startCursors ...string) collectResult {
	if maxPages <= 0 {
		maxPages = 1
	}
	var posts []*feed.Post
	bottom := ""
	cursor := ""
	if len(startCursors) > 0 {
		cursor = startCursors[0]
	}
	origin := cursor
	pageOrigins := make(map[string]string)
	reason := stopExhausted
	var fetchErr error
	for i := 0; i < maxPages; i++ {
		page, err := fetch(cursor)
		if err != nil {
			fetchErr = err
			feed.SortByTime(posts)
			return collectResult{Posts: posts, BottomCursor: bottom, OriginCursor: origin, PageOrigins: pageOrigins, Reason: stopError, FetchErr: err}
		}
		if page == nil {
			reason = stopExhausted
			break
		}
		for _, post := range page.Posts {
			if post != nil && post.ID != "" {
				pageOrigins[post.ID] = cursor
			}
		}
		posts = append(posts, page.Posts...)
		if page.BottomCursor != "" {
			bottom = page.BottomCursor
		}
		// Caught up if this page already reaches the watermark
		// (ordinary posts only; bundled items excluded).
		if watermark != "" && pageCoversWatermark(page.Posts, watermark) {
			reason = stopCaughtUp
			break
		}
		if page.BottomCursor == "" {
			// Genuinely terminal page: no next cursor available.
			reason = stopExhausted
			break
		}
		if page.BottomCursor == cursor {
			// Server repeated our cursor: no progress, but the gap
			// is NOT proven covered. Retain the resume point
			// instead of clearing pending catch-up as exhausted.
			reason = stopRepeatedCursor
			break
		}
		if i == maxPages-1 {
			reason = stopCapMore
			break
		}
		cursor = page.BottomCursor
	}
	feed.SortByTime(posts)
	return collectResult{Posts: posts, BottomCursor: bottom, OriginCursor: origin, PageOrigins: pageOrigins, Reason: reason, FetchErr: fetchErr}
}

// collectPollPagesFrom is collectPollPages with an explicit start
// cursor (resume) — see collectPollPages.
func collectPollPagesFrom(fetch pollPageFetcher, startCursor, watermark string, maxPages int) collectResult {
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
// watermarkOf reads LastTweetID under the same lock commits take.
func watermarkOf(locker interface {
	Lock()
	Unlock()
}, fm *FeedPortalMetadata) string {
	if fm == nil {
		return ""
	}
	locker.Lock()
	defer locker.Unlock()
	return fm.LastTweetID
}

func oldestPostID(posts []*feed.Post) string {
	oldest := ""
	for _, p := range posts {
		if p == nil {
			continue
		}
		if oldest == "" || compareTweetIDs(p.ID, oldest) < 0 {
			oldest = p.ID
		}
	}
	return oldest
}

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

// successfulPrefixID returns the highest ID in the successful prefix
// of posts (ascending ID order) starting above current. A failed post
// stops the prefix: later successes must not let the watermark jump
// over it. Failures at/below current are already behind the
// watermark and do not block progress.
func successfulPrefixID(posts []*feed.Post, succeeded map[string]bool, current string) string {
	sorted := make([]*feed.Post, 0, len(posts))
	for _, p := range posts {
		if p != nil {
			sorted = append(sorted, p)
		}
	}
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && compareTweetIDs(sorted[j].ID, sorted[j-1].ID) < 0; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	best := current
	for _, p := range sorted {
		if compareTweetIDs(p.ID, current) <= 0 {
			continue
		}
		if !succeeded[p.ID] {
			break
		}
		if compareTweetIDs(p.ID, best) > 0 {
			best = p.ID
		}
	}
	return best
}

// matchingPosts returns the posts authored (or reposted-original
// authored) by authorID, preserving input order.
func matchingPosts(posts []*feed.Post, authorID string) []*feed.Post {
	var out []*feed.Post
	for _, post := range posts {
		if post == nil {
			continue
		}
		eff := post
		if post.IsRepost && post.RepostOf != nil {
			eff = post.RepostOf
		}
		if eff.AuthorID == authorID || post.AuthorID == authorID {
			out = append(out, post)
		}
	}
	return out
}

// windowFullySettled reports whether every post in the fetched
// window has a settled outcome recorded. Posts outside the window
// (later pages still unsettled) do not block advancing past this
// window: their retry origins / checkpoint cursors carry them.
func windowFullySettled(posts []*feed.Post, settled map[string]bool) bool {
	for _, post := range posts {
		if post == nil || post.ID == "" {
			continue
		}
		if !settled[post.ID] {
			return false
		}
	}
	return true
}

// retryJobContains reports whether id is a member of a retry job's
// ID set. Nil sets (checkpoint jobs) contain everything.
func retryJobContains(ids []string, id string) bool {
	if ids == nil {
		return true
	}
	for _, existing := range ids {
		if existing == id {
			return true
		}
	}
	return false
}

// inRangeMatchingPosts returns author-matching posts inside the
// checkpoint's range: out-of-range matches carry no outcome in
// windowSettled and must not block cursor advancement.
func inRangeMatchingPosts(posts []*feed.Post, cp *BreakoutCheckpoint, authorID string) []*feed.Post {
	var out []*feed.Post
	for _, post := range matchingPosts(posts, authorID) {
		if cp == nil || cp.contains(post.ID) {
			out = append(out, post)
		}
	}
	return out
}

// parsePollIntervalValue parses the whole trimmed value as an
// integer (Sscanf would accept "1.5" as 1), then bounds-checks.
func parsePollIntervalValue(value string) (int, bool) {
	secs, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || !validPollIntervalSecs(secs) {
		return 0, false
	}
	return secs, true
}

// reposterCachedName returns the warmed-cache display name for a
// reposter ID: Name, then @ScreenName, then "". Cache-only (no
// fetch): the poll warm-up already backfilled authors before
// conversion, so a miss here means X never answered the lookup.
func (tc *TwitterClient) reposterCachedName(id string) string {
	cn, ch := tc.cachedAuthorLabel(id)
	if cn != "" {
		return cn
	}
	if ch != "" {
		return "@" + ch
	}
	return ""
}

// reposterDisplayName names the user who reposted post (for the
// "Forwarded by" line): embedded record merged with the cached
// name (cache beats handle-only), then @screen_name, then the
// raw numeric ID. Returns "" for non-reposts.
func reposterDisplayName(post *feed.Post, cachedName string) string {
	if post == nil || !post.IsRepost {
		return ""
	}
	// Merge rule: a cached display name beats an embedded
	// handle-only record (same as feedAuthorLabelLookup).
	name, handle := "", ""
	if post.Author != nil {
		name = post.Author.Name
		handle = post.Author.ScreenName
	}
	if name == "" && cachedName != "" {
		name = cachedName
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

func postIDs(posts []*feed.Post) []string {
	out := make([]string, 0, len(posts))
	for _, p := range posts {
		if p != nil && p.ID != "" {
			out = append(out, p.ID)
		}
	}
	return out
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
// Handles stay installed until the old loop has exited, so a start
// racing a stop waits on the same done channel instead of seeing an
// empty generation and overlapping the dying loop.
func (tc *TwitterClient) startFeedPoller(ctx context.Context) {
	if !tc.connector.feedEnabled() || tc.client == nil {
		return
	}
	pollCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	tc.feedPollLock.Lock()
	if tc.feedPollDisconnected {
		tc.feedPollLock.Unlock()
		cancel()
		return
	}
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

// nextStopGeneration returns the generation a stop loop should
// wait on next: nil when the stopped generation is no longer
// installed (handles may be cleared), otherwise the replacement
// generation that raced in. Pure core for tests.
func nextStopGeneration(tracked, installed chan struct{}) chan struct{} {
	if installed == nil || installed == tracked {
		return nil
	}
	return installed
}

func (tc *TwitterClient) stopFeedPoller() {
	tc.feedPollLock.Lock()
	cancel := tc.feedPollCancel
	done := tc.feedPollDone
	tc.feedPollLock.Unlock()
	if cancel != nil {
		cancel()
	}
	// Wait for the loop to actually exit: cancel alone doesn't stop an
	// in-flight poll from fetching/converting/queueing. After this
	// returns, no poll goroutine for the stopped generation can queue.
	// Handles are cleared only if they still belong to this generation
	// (a concurrent start may have replaced them while we waited).
	if done != nil {
		<-done
	}
	// A start that raced us installed a NEW generation while we
	// waited; Disconnect must not leave it running. Loop until the
	// installed generation is the (already-cancelled) one we
	// stopped or none is installed.
	for {
		tc.feedPollLock.Lock()
		curCancel, curDone := tc.feedPollCancel, tc.feedPollDone
		next := nextStopGeneration(done, curDone)
		if next == nil {
			if curDone == done && done != nil {
				tc.feedPollDone = nil
				tc.feedPollCancel = nil
			}
			tc.feedPollLock.Unlock()
			break
		}
		tc.feedPollLock.Unlock()
		if curCancel != nil {
			curCancel()
		}
		<-curDone
		// Track the generation we just stopped: comparing the next
		// installed generation against the ORIGINAL one would loop
		// forever on its already-closed done channel.
		done = curDone
	}
}

// feedSource is one mirror room the poller maintains: the chronological
// followers timeline ("home") or the algorithmic for-you timeline.
type feedSource struct {
	kind string // metadata Kind: "home" | "foryou"
	key  networkid.PortalKey
}

func (tc *TwitterClient) feedSources() []feedSource {
	return []feedSource{
		{kind: "home", key: tc.feedHomePortalKey()},
		{kind: "foryou", key: tc.feedForYouPortalKey()},
	}
}

func (tc *TwitterClient) feedPollLoop(ctx context.Context) {
	// Seed immediately so the rooms exist and have recent posts, then poll.
	for _, src := range tc.feedSources() {
		tc.feedPollOnce(ctx, src, true)
	}
	interval := tc.feedPollInterval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, src := range tc.feedSources() {
				tc.feedPollOnce(ctx, src, false)
			}
			// `feed set poll_interval` takes effect on the next
			// cycle without a poller restart.
			if next := tc.feedPollInterval(); next != interval {
				interval = next
				ticker.Reset(interval)
			}
		}
	}
}

// feedPollOnce fetches one timeline page for a single mirror source and
// delivers posts newer than its watermark. seed=true also delivers when no
// watermark exists yet (first run) and creates the portal. The followers
// source additionally fans out to breakouts; foryou never does.
func (tc *TwitterClient) feedPollOnce(ctx context.Context, src feedSource, seed bool) {
	if ctx.Err() != nil {
		return
	}
	log := zerolog.Ctx(ctx).With().Str("feed_poll", "true").Logger()

	home, err := tc.ensureFeedPortal(ctx, src.key, src.kind, "")
	if err != nil {
		log.Err(err).Str("feed_kind", src.kind).Msg("Failed to ensure feed portal")
		return
	}
	isFollowers := src.kind == "home"

	// Queue a chat resync so the room is created/named on first sight.
	tc.queueFeedChatInfo(ctx, home)

	// Fetch with catch-up: if more than one page of posts arrived since
	// the last poll, follow the bottom cursor until the previous
	// watermark is reached, so no posts are skipped by a short page.
	// On a fetch failure mid-catch-up, deliver what we have and keep the
	// bottom cursor so the next poll resumes instead of losing the gap.
	prevWatermark := ""
	pendingCursor, pendingStop := "", ""
	pendingActive := false
	errRevAtPollStart := errorRevisionLocked(&tc.feedVarsLock, feedMetaOf(home))
	if fm := feedMetaOf(home); fm != nil {
		prevWatermark = watermarkOf(&tc.feedVarsLock, fm)
		pendingCursor, pendingStop, pendingActive = fm.PendingCursor, fm.PendingStopBefore, fm.PendingActive
		// Retry work is replayed in a separate bounded scan below.
		// It must NOT hijack the main scan's start cursor: a
		// permanently rejected post would otherwise pin every poll
		// to its old page origin and head posts would never flow.
	}
	// Resume an interrupted catch-up gap from its saved cursor toward
	// its original stopping watermark; otherwise start at the head and
	// stop at the previous watermark. Either way, an interrupted result
	// (fetch error or page cap before the stop watermark) is persisted
	// as pending state below instead of being lost.
	stopBefore := prevWatermark
	startCursor := ""
	if catchupPending(pendingCursor, pendingStop, pendingActive) {
		stopBefore = pendingStop
		startCursor = pendingCursor
		// A resumed seed (empty stop) must keep the empty-stop
		// delivery semantics below (completed=false while capped).
		if pendingStop == "" && prevWatermark != "" {
			// Legacy: empty stop with a watermark means resume
			// toward head-of-gap; keep stopBefore empty only for
			// true first-seed resumes (prevWatermark=="").
			stopBefore = ""
		}
	}
	// Breakout replay (followers source only): if a previous poll missed
	// breakout delivery (lookup failure / roomless), its checkpoint range
	// may already be below the live watermark, where head pages never
	// reach. Fetch that range first (from the saved cursor toward below
	// FromID) and remember it for breakout-only delivery below --
	// before the checkpoint can be cleared. Home already has these
	// posts; bridgev2 dedup makes any overlap a no-op.
	var replayPosts []*feed.Post
	replayScanComplete := false
	var replayRes collectResult
	hasReplayRes := false
	// Identity of the checkpoint range/origin that produced
	// replayRes; cursor advancement applies only while the live
	// checkpoint still matches it (lookup-failure extension during
	// this poll rebases the range and must not inherit it).
	var replayRangeFrom, replayRangeTo, replayRangeCursor string
	if fm0 := feedMetaOf(home); isFollowers && fm0 != nil && fm0.BreakoutCheckpoint != nil && fm0.BreakoutCheckpoint.needsReplay() {
		cp := fm0.BreakoutCheckpoint
		// Stop watermark: the post just below the range. Using FromID
		// itself as stop means the collector stops once a page contains
		// FromID (already-delivered territory) -- correct coverage.
		// The cursor is NOT advanced here: on an incomplete scan the
		// fetched pages may never be delivered (breakout lookup
		// failure this poll), and advancing past them would strand
		// the unsettled posts below the saved cursor. Advancement
		// happens after delivery, only when nothing fetched is
		// left unsettled (see below).
		replayRangeFrom, replayRangeTo, replayRangeCursor = cp.FromID, cp.ToID, cp.Cursor
		replayRes = collectPollPagesFrom(func(cursor string) (*feed.Page, error) {
			return tc.fetchTimelinePageForKind(ctx, src.kind, 50, cursor)
		}, cp.Cursor, cp.FromID, maxPollCatchupPages)
		if replayRes.FetchErr != nil {
			// Record before the partial-delivery decision so the
			// poll-tail revision clear cannot erase it (finding:
			// latest observed replay failure stays visible).
			setLastError(&tc.feedVarsLock, feedMetaOf(home), replayRes.FetchErr.Error())
		}
		hasReplayRes = true
		replayScanComplete = pollStopCompleted(replayRes.Reason)
		if replayScanComplete {
			cp.Covered = true
		}
		for _, rp := range replayRes.Posts {
			if compareTweetIDs(rp.ID, cp.FromID) >= 0 && compareTweetIDs(rp.ID, cp.ToID) <= 0 {
				replayPosts = append(replayPosts, rp)
			}
		}
		cp.addUnsettled(postIDs(replayPosts)...)
		if len(replayPosts) > 0 {
			tc.warmFeedAuthorCache(ctx, replayPosts)
			tc.cacheFeedAuthors(replayPosts)
		}
	}
	scan := collectPollPagesFrom(func(cursor string) (*feed.Page, error) {
		return tc.fetchTimelinePageForKind(ctx, src.kind, 50, cursor)
	}, startCursor, stopBefore, maxPollCatchupPages)
	posts, bottomCursor, stopReason := scan.Posts, scan.BottomCursor, scan.Reason
	// Preserve the original fetch error verbatim (bad query override
	// vs network failure must stay distinguishable in feed status).
	fetchErr := scan.FetchErr
	completed := pollStopCompleted(stopReason)
	// First seed (no stop, no watermark) uses the same completion
	// rule: caught-up/exhausted complete; cap/error/repeated keep
	// pending. A repeated cursor proves nothing about the
	// remaining history.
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
	tc.warmFeedAuthorCache(ctx, page.Posts)
	tc.cacheFeedAuthors(page.Posts)
	// Record this page's authors as seen NOW (delivery records the
	// same set moments later) so the post-warm member sync below
	// already lists them with UserInfo this cycle.
	if fmHome := feedMetaOf(home); fmHome != nil {
		homeVars := tc.feedVariables(home)
		withFeedVarsLock(&tc.feedVarsLock, func() {
			for _, p := range homeVars.Filter(page.Posts) {
				if ea := p.EffectiveAuthor().AuthorID; ea != "" {
					recordSeenAuthorLocked(fmHome, ea)
				}
			}
		})
	}
	// Member profiles were synced at poll start (ensureFeedPortal),
	// before this fetch warmed the cache. Re-sync now so cached
	// authors land in the room with names/avatars on this cycle.
	home.UpdateInfo(ctx, tc.feedChatInfo(home), tc.userLogin, nil, time.Time{})

	// Restart safety: a capped/errored scan must persist its
	// continuation BEFORE any delivery can save a newer watermark.
	// Otherwise a restart mid-poll loses the unread gap: the head
	// scan would stop at the advanced watermark and never reach
	// the gap's posts. The continuation is the scan's bottom
	// cursor (resume walks down from there) + the ORIGINAL stop;
	// posts in the already-fetched window re-deliver harmlessly
	// via bridgev2 dedup if the process dies between here and the
	// tail save.
	if !completed {
		if fmPre := feedMetaOf(home); fmPre != nil {
			// Keep the window ORIGIN durable until its posts are
			// settled or recorded for retry: a restart resumes by
			// re-walking this window (dedup makes re-delivery a
			// no-op), never from below undelivered posts. The tail
			// save below advances PendingCursor to the bottom only
			// after this poll's delivery + retry recording.
			withFeedVarsLock(&tc.feedVarsLock, func() {
				fmPre.PendingCursor = scan.OriginCursor
				fmPre.PendingStopBefore = stopBefore
				fmPre.PendingActive = true
				_ = home.Save(ctx)
			})
		}
	}

	// Load breakout portals for this receiver. If the lookup fails,
	// deliver to home only WITHOUT advancing anything breakouts would
	// need: home's watermark advance is per-post in deliverFeedPost,
	// so skip breakout delivery this cycle and let the next poll's
	// catch-up (head page still contains the gap's posts while they
	// are recent) retry them. Roomless breakouts (room creation failed
	// earlier) are skipped entirely so their watermark stays put.
	var breakouts []*bridgev2.Portal
	skipBreakouts := !isFollowers
	if isFollowers {
		var breakoutErr error
		breakouts, breakoutErr = tc.feedBreakoutPortals(ctx)
		if breakoutErr != nil {
			log.Warn().Err(breakoutErr).Msg("Failed to load feed breakout portals; skipping breakout delivery this poll")
			tc.noteFeedError(ctx, home, breakoutErr)
			skipBreakouts = true
		}
	}
	var readyBreakouts []*bridgev2.Portal
	var roomlessBreakouts []*bridgev2.Portal
	for _, bp := range breakouts {
		if bp.MXID == "" {
			// Retry room creation: a portal saved while creation
			// failed at `feed breakout` time would otherwise never
			// replay its checkpoint. Success joins replay below;
			// failure keeps it roomless (checkpoint retained).
			if cerr := bp.CreateMatrixRoom(ctx, tc.userLogin, tc.feedChatInfo(bp)); cerr == nil && bp.MXID != "" {
				readyBreakouts = append(readyBreakouts, bp)
				continue
			} else if cerr != nil {
				log.Warn().Err(cerr).Str("portal", string(bp.PortalKey.ID)).Msg("Failed to create room for roomless breakout; keeping checkpoint pending")
			}
			// Roomless (creation failed earlier): never deliver and
			// never advance its watermark past queued events bridgev2
			// would drop. Track the missed range on the breakout's OWN
			// checkpoint so it replays once the room exists.
			roomlessBreakouts = append(roomlessBreakouts, bp)
			continue
		}
		readyBreakouts = append(readyBreakouts, bp)
	}
	breakouts = readyBreakouts
	if len(roomlessBreakouts) > 0 && len(posts) > 0 {
		for _, bp := range roomlessBreakouts {
			bm := feedMetaOf(bp)
			if bm == nil || bm.AuthorID == "" {
				continue
			}
			var oldest, newest string
			for _, post := range posts {
				eff := post
				if post.IsRepost && post.RepostOf != nil {
					eff = post.RepostOf
				}
				if eff.AuthorID == bm.AuthorID || post.AuthorID == bm.AuthorID {
					if oldest == "" || compareTweetIDs(post.ID, oldest) < 0 {
						oldest = post.ID
					}
					if newest == "" || compareTweetIDs(post.ID, newest) > 0 {
						newest = post.ID
					}
				}
			}
			if oldest == "" {
				continue
			}
			cp := bm.BreakoutCheckpoint
			if cp == nil {
				cp = &BreakoutCheckpoint{FromID: oldest, ToID: newest, Cursor: scan.OriginCursor}
				bm.BreakoutCheckpoint = cp
			}
			cp.extend(oldest, newest, scan.OriginCursor, postIDs(matchingPosts(posts, bm.AuthorID)))
			var saveErr error
			withFeedVarsLock(&tc.feedVarsLock, func() { saveErr = bp.Save(ctx) })
			if saveErr != nil {
				err := saveErr
				// Breakout checkpoint not durable: keep the same
				// window pending on home's checkpoint too, so a
				// restart cannot lose it after home advances.
				log.Warn().Err(err).Msg("Failed to save roomless breakout checkpoint; retaining window on home checkpoint")
				if fmHome := feedMetaOf(home); fmHome != nil {
					hcp := fmHome.BreakoutCheckpoint
					if hcp == nil {
						hcp = &BreakoutCheckpoint{FromID: oldest, ToID: newest, Cursor: scan.OriginCursor}
						fmHome.BreakoutCheckpoint = hcp
					}
					hcp.extend(oldest, newest, scan.OriginCursor, postIDs(matchingPosts(posts, bm.AuthorID)))
					withFeedVarsLock(&tc.feedVarsLock, func() { _ = home.Save(ctx) })
				}
			}
		}
	}

	if skipBreakouts {
		// Record the missed range + resume cursor so a later healthy
		// poll replays it to breakouts even after home advanced past
		// it. The range is only cleared after replay delivery (below).
		if fm := feedMetaOf(home); fm != nil && len(posts) > 0 {
			oldest, newest := posts[0].ID, posts[len(posts)-1].ID
			cp := fm.BreakoutCheckpoint
			if cp == nil {
				cp = &BreakoutCheckpoint{FromID: oldest, ToID: newest, Cursor: scan.OriginCursor}
				fm.BreakoutCheckpoint = cp
			}
			// extend() stores this segment's origin and rebases the
			// cursor when the range grows newer-ward (the previous
			// origin can point below the new posts and never fetch
			// them).
			cp.extend(oldest, newest, scan.OriginCursor, postIDs(posts))
			withFeedVarsLock(&tc.feedVarsLock, func() { _ = home.Save(ctx) })
		}
	}
	homeVars := tc.feedVariables(home)
	queuedHome := make(map[string]networkid.MessageID)
	queuedByPortal := make(map[string]map[string]networkid.MessageID)
	queuedFor := func(bp *bridgev2.Portal) map[string]networkid.MessageID {
		key := string(bp.PortalKey.ID)
		m, ok := queuedByPortal[key]
		if !ok {
			m = make(map[string]networkid.MessageID)
			queuedByPortal[key] = m
		}
		return m
	}
	for _, post := range page.Posts {
		tc.deliverFeedPostBatch(ctx, home, post, homeVars.Filter([]*feed.Post{post}), seed, pendingCursor != "", stopBefore, queuedHome, originForPost(scan, page.Posts, post))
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
				if bm2 := feedMetaOf(bp); bm2 != nil && bm2.BreakoutCheckpoint != nil && bm2.BreakoutCheckpoint.FromID != "" && !resumedBP {
					// Head poll only: deliver against this breakout's
					// own missed-range lower boundary. On a resumed
					// scan the main stop already bounds the gap;
					// replacing it with FromID would block gap posts
					// between the main stop and FromID.
					bStop = bm2.BreakoutCheckpoint.FromID
					resumedBP = true
				}
				tc.deliverFeedPostBatch(ctx, bp, post, tc.feedVariables(bp).Filter([]*feed.Post{post}), seed, resumedBP, bStop, queuedFor(bp), originForPost(scan, page.Posts, post))
			}
		}
	}

	// Per-breakout retry + roomless-checkpoint replay. Breakout
	// RetryIDs (queue rejects / conversion failures) live below the
	// breakout's live watermark once later posts advanced it, so the
	// head scan above never re-fetches them; replay them here from
	// their recorded page origins. A roomless breakout that has now
	// gained a room replays its own checkpoint the same way.
	if !skipBreakouts {
		for _, bp := range breakouts {
			bm := feedMetaOf(bp)
			if bm == nil || bm.AuthorID == "" {
				continue
			}
			snap := retrySnapshotLocked(&tc.feedVarsLock, bm)
			genSnap := map[string]uint64{}
			for _, id := range snap.RetryIDs {
				genSnap[id] = retryGenerationOf(snap, id)
			}
			retryIDs := snap.RetryIDs
			var cp *BreakoutCheckpoint
			if bm.BreakoutCheckpoint != nil && bm.BreakoutCheckpoint.needsReplay() {
				cp = bm.BreakoutCheckpoint
			}
			if len(retryIDs) == 0 && cp == nil {
				continue
			}
			type fetchJob struct {
				origin       string
				stop         string
				isCheckpoint bool
				retryIDs     []string
			}
			var jobs []fetchJob
			// One scan per page origin, stopping at the group's
			// lowest retry ID: 50 rejects from one page fetch once.
			for origin, ids := range retryGroupsByOrigin(snap) {
				jobs = append(jobs, fetchJob{origin: origin, stop: lowestRetryID(ids), retryIDs: ids})
			}
			if cp != nil {
				jobs = append(jobs, fetchJob{origin: cp.Cursor, stop: cp.FromID, isCheckpoint: true})
			}
			for _, job := range jobs {
				res := collectPollPagesFrom(func(cursor string) (*feed.Page, error) {
					return tc.fetchTimelinePageForKind(ctx, src.kind, 50, cursor)
				}, job.origin, job.stop, maxPollCatchupPages)
				if res.FetchErr != nil && len(res.Posts) == 0 {
					setLastError(&tc.feedVarsLock, bm, res.FetchErr.Error())
					continue
				}
				if res.FetchErr != nil {
					setLastError(&tc.feedVarsLock, bm, res.FetchErr.Error())
				}
				// Capped window: deliver the retry IDs found in it
				// first (below), then continue only the unreached
				// IDs from the bottom cursor.
				tc.warmFeedAuthorCache(ctx, res.Posts)
				tc.cacheFeedAuthors(res.Posts)
				windowSettled := make(map[string]bool, len(res.Posts))
				for _, post := range res.Posts {
					// Restrict to the job's own work: retry jobs
					// deliver only their recorded IDs (same-page
					// neighbors are not retry work), checkpoint
					// jobs only their range.
					if !job.isCheckpoint && !retryJobContains(job.retryIDs, post.ID) {
						continue
					}
					if job.isCheckpoint && cp != nil && !cp.contains(post.ID) {
						continue
					}
					matched := matchingPosts([]*feed.Post{post}, bm.AuthorID)
					if len(matched) == 0 {
						continue
					}
					// Only matching posts enter this breakout's
					// checkpoint; unrelated authors fetched in the
					// same window must not strand it pending.
					if job.isCheckpoint && cp != nil && cp.contains(post.ID) {
						cp.addUnsettled(post.ID)
					}
					filteredBP := tc.feedVariables(bp).Filter([]*feed.Post{post})
					if len(filteredBP) == 0 {
						if !job.isCheckpoint && clearRetryLocked(&tc.feedVarsLock, bm, post.ID) {
							withFeedVarsLock(&tc.feedVarsLock, func() { _ = bp.Save(ctx) })
						}
						if job.isCheckpoint && cp != nil && cp.contains(post.ID) {
							cp.settle(post.ID)
						}
						windowSettled[post.ID] = true
						continue
					}
					ok := tc.deliverFeedPostBatch(ctx, bp, post, filteredBP, seed, true, job.stop, queuedFor(bp), originForPost(res, res.Posts, post))
					windowSettled[post.ID] = ok
					if job.isCheckpoint && cp != nil && cp.contains(post.ID) && ok {
						cp.settle(post.ID)
					}
				}
				if job.isCheckpoint && cp != nil {
					if pollStopCompleted(res.Reason) {
						cp.Covered = true
					} else if res.Reason == stopCapMore && res.BottomCursor != "" && windowFullySettled(inRangeMatchingPosts(res.Posts, cp, bm.AuthorID), windowSettled) {
						cp.Cursor = res.BottomCursor
					}
				}
				if !job.isCheckpoint && res.Reason == stopCapMore {
					// Continue only IDs this window did not reach;
					// found IDs keep their containing-page origin
					// (deliverFeedPostBatch rewrites on fresh
					// capture) or were settled above.
					found := make(map[string]bool, len(res.Posts))
					for _, post := range res.Posts {
						if post != nil {
							found[post.ID] = true
						}
					}
					changedRetry := false
					for _, id := range job.retryIDs {
						if !found[id] {
							recordRetryContinuationGuardedLocked(&tc.feedVarsLock, bm, id, genSnap[id], job.origin, res.BottomCursor)
							changedRetry = true
						}
					}
					if changedRetry {
						withFeedVarsLock(&tc.feedVarsLock, func() { _ = bp.Save(ctx) })
					}
				}
				if res.Reason == stopExhausted {
					// Terminal scan from a valid origin: IDs it did
					// not find (e.g. deleted posts) retire instead
					// of re-scanning every poll forever.
					found := make(map[string]bool, len(res.Posts))
					for _, post := range res.Posts {
						if post != nil {
							found[post.ID] = true
						}
					}
					retireUnreachedRetriesLocked(&tc.feedVarsLock, bm, found, job.origin, res.Reason)
					withFeedVarsLock(&tc.feedVarsLock, func() { _ = bp.Save(ctx) })
				}
			}
			if cp != nil && !cp.needsReplay() {
				bm.BreakoutCheckpoint = nil
			}
			withFeedVarsLock(&tc.feedVarsLock, func() { _ = bp.Save(ctx) })
		}
	}

	// Replay missed breakout range (breakouts only; home has these).
	// A post counts delivered only when every matching ready breakout
	// accepted it (or intentionally filtered it); a queue rejection
	// stays pending via that breakout's RetryIDs.
	if hasReplayRes && !replayScanComplete && replayRes.Reason == stopCapMore && replayRes.BottomCursor != "" && len(replayPosts) == 0 {
		// Capped window with no in-range posts (head-origin
		// checkpoint buried under >3 pages of new posts): advance
		// past the fetched window anyway, or every poll re-fetches
		// the same head window forever. Fetch errors keep state.
		// Non-empty capped windows advance only after delivery
		// settles this window (below); a rejected post there stays
		// reachable from the un-advanced cursor / its retry origin.
		if fmC := feedMetaOf(home); fmC != nil && fmC.BreakoutCheckpoint != nil && fmC.BreakoutCheckpoint.matchesRange(replayRangeFrom, replayRangeTo, replayRangeCursor) {
			fmC.BreakoutCheckpoint.Cursor = replayRes.BottomCursor
			withFeedVarsLock(&tc.feedVarsLock, func() { _ = home.Save(ctx) })
		}
		goto afterHomeReplay
	}
	if !skipBreakouts && len(replayPosts) > 0 {
		for _, post := range replayPosts {
			settled := true
			// Roomless matching breakouts cannot receive now; persist
			// their missed copy on their own checkpoint before the
			// global item settles, or the copy is lost when the
			// ordinary scan no longer contains the post.
			retainFailed := false
			for _, bp := range roomlessBreakouts {
				bm := feedMetaOf(bp)
				if bm == nil || bm.AuthorID == "" {
					continue
				}
				if len(matchingPosts([]*feed.Post{post}, bm.AuthorID)) == 0 {
					continue
				}
				cp := bm.BreakoutCheckpoint
				if cp == nil {
					cp = &BreakoutCheckpoint{FromID: post.ID, ToID: post.ID, Cursor: originForPost(replayRes, replayRes.Posts, post)}
					bm.BreakoutCheckpoint = cp
				}
				cp.extend(post.ID, post.ID, originForPost(replayRes, replayRes.Posts, post), []string{post.ID})
				var saveErr error
				withFeedVarsLock(&tc.feedVarsLock, func() { saveErr = bp.Save(ctx) })
				if saveErr != nil {
					retainFailed = true
				}
			}
			if retainFailed {
				settled = false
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
					if !tc.deliverFeedPostBatch(ctx, bp, post, tc.feedVariables(bp).Filter([]*feed.Post{post}), seed, true, "", queuedFor(bp), originForPost(replayRes, replayRes.Posts, post)) {
						settled = false
					}
				}
			}
			if fmR := feedMetaOf(home); fmR != nil && fmR.BreakoutCheckpoint != nil {
				if settled {
					fmR.BreakoutCheckpoint.settle(post.ID)
				} else {
					fmR.BreakoutCheckpoint.addUnsettled(post.ID)
				}
			}
		}
		// Advance the replay cursor only now, and only if every
		// post in the fetched window settled. Unsettled posts on
		// later pages do not block this window; rejected posts in
		// this window stay retryable from their own page origins.
		if fmR := feedMetaOf(home); fmR != nil && fmR.BreakoutCheckpoint != nil && hasReplayRes && !replayScanComplete && replayRes.BottomCursor != "" {
			settledWindow := make(map[string]bool, len(replayPosts))
			for _, post := range replayPosts {
				settledWindow[post.ID] = true
			}
			for _, id := range fmR.BreakoutCheckpoint.Unsettled {
				if settledWindow[id] {
					settledWindow[id] = false
				}
			}
			if windowFullySettled(replayPosts, settledWindow) && fmR.BreakoutCheckpoint.matchesRange(replayRangeFrom, replayRangeTo, replayRangeCursor) {
				fmR.BreakoutCheckpoint.Cursor = replayRes.BottomCursor
			}
		}
		withFeedVarsLock(&tc.feedVarsLock, func() { _ = home.Save(ctx) })
	}
afterHomeReplay:
	// Home retry replay: separate bounded scans from recorded page
	// origins, grouped so same-origin rejects fetch once. Keeps the
	// head scan flowing even if a retry can never succeed. Runs
	// even when breakout lookup failed: home delivery does not
	// depend on breakout enumeration.
	{
		snap := retrySnapshotLocked(&tc.feedVarsLock, feedMetaOf(home))
		if len(snap.RetryIDs) > 0 {
			genSnap := map[string]uint64{}
			for _, id := range snap.RetryIDs {
				genSnap[id] = retryGenerationOf(snap, id)
			}
			for origin, ids := range retryGroupsByOrigin(snap) {
				stop := lowestRetryID(ids)
				res := collectPollPagesFrom(func(cursor string) (*feed.Page, error) {
					return tc.fetchTimelinePageForKind(ctx, src.kind, 50, cursor)
				}, origin, stop, maxPollCatchupPages)
				if res.FetchErr != nil && len(res.Posts) == 0 {
					setLastError(&tc.feedVarsLock, feedMetaOf(home), res.FetchErr.Error())
					continue
				}
				if res.FetchErr != nil {
					setLastError(&tc.feedVarsLock, feedMetaOf(home), res.FetchErr.Error())
				}
				tc.warmFeedAuthorCache(ctx, res.Posts)
				tc.cacheFeedAuthors(res.Posts)
				for _, post := range res.Posts {
					if !postIDInRetryLocked(&tc.feedVarsLock, feedMetaOf(home), post.ID) {
						continue
					}
					homeVarsRetry := tc.feedVariables(home)
					filteredRetry := homeVarsRetry.Filter([]*feed.Post{post})
					if len(filteredRetry) == 0 {
						// Room now filters it out: clear retry work
						// (deliverFeedPostBatch's filtered path does
						// not clear by itself for non-retry callers).
						if clearRetryLocked(&tc.feedVarsLock, feedMetaOf(home), post.ID) {
							withFeedVarsLock(&tc.feedVarsLock, func() { _ = home.Save(ctx) })
						}
						continue
					}
					_ = tc.deliverFeedPostBatch(ctx, home, post, filteredRetry, seed, true, stop, queuedHome, originForPost(res, res.Posts, post))
				}
				if res.Reason == stopCapMore {
					// Continue only IDs this window did not reach;
					// found IDs were just delivered/settled above.
					found := make(map[string]bool, len(res.Posts))
					for _, post := range res.Posts {
						if post != nil {
							found[post.ID] = true
						}
					}
					changedRetry := false
					for _, id := range ids {
						if !found[id] {
							recordRetryContinuationGuardedLocked(&tc.feedVarsLock, feedMetaOf(home), id, genSnap[id], origin, res.BottomCursor)
							changedRetry = true
						}
					}
					if changedRetry {
						withFeedVarsLock(&tc.feedVarsLock, func() { _ = home.Save(ctx) })
					}
				}
				if res.Reason == stopExhausted {
					found := make(map[string]bool, len(res.Posts))
					for _, post := range res.Posts {
						if post != nil {
							found[post.ID] = true
						}
					}
					retireUnreachedRetriesLocked(&tc.feedVarsLock, feedMetaOf(home), found, origin, res.Reason)
					withFeedVarsLock(&tc.feedVarsLock, func() { _ = home.Save(ctx) })
				}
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
		// All pending/checkpoint mutations and the save happen
		// under one feedVarsLock hold: the snapshot reads above take
		// it, and bare writes here raced the management-room setters
		// and concurrent Save marshals. clearLastErrorIfRevision
		// takes the lock itself, so it runs before the hold.
		changed := false
		if fetchErr == nil && clearLastErrorIfRevision(&tc.feedVarsLock, fm, errRevAtPollStart) {
			changed = true
		}
		var saveErr error
		withFeedVarsLock(&tc.feedVarsLock, func() {
			if completed {
				// Scan finished. Pending catch-up state clears; any
				// retry work resumes from its recorded page origin
				// next poll (never from this scan's bottom cursor,
				// which can point below the retried posts).
				if fm.PendingCursor != "" || fm.PendingStopBefore != "" || fm.PendingActive {
					fm.PendingCursor, fm.PendingStopBefore, fm.PendingActive = "", "", false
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
			if changed {
				saveErr = home.Save(ctx)
			}
		})
		if saveErr != nil {
			log.Warn().Err(saveErr).Msg("Failed to save feed poll state")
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
		// Strictly below the stop is blocked; the stop post itself is
		// the retry boundary and must be delivered (dedup makes
		// re-delivery of an already-sent stop post a no-op).
		return compareTweetIDs(postID, stopBefore) < 0
	}
	if live == "" {
		return false
	}
	return compareTweetIDs(postID, live) <= 0
}

// deliverFeedPost attempts one post delivery. Returns true when the
// post is settled for this.portal: queued-and-accepted, OR filtered
// out by this room's vars (intentional skip). False means retryable
// failure (conversion error or synchronous queue rejection) -- the
// caller must not mark the post delivered/replayed.
func (tc *TwitterClient) deliverFeedPost(ctx context.Context, portal *bridgev2.Portal, post *feed.Post, filtered []*feed.Post, seed, resumed bool, stopBefore string, retryOrigins ...string) bool {
	origin := ""
	if len(retryOrigins) > 0 {
		origin = retryOrigins[0]
	}
	return tc.deliverFeedPostBatch(ctx, portal, post, filtered, seed, resumed, stopBefore, nil, origin)
}

// deliverFeedPostBatch is deliverFeedPost with the poll loop's
// accepted-IDs set for this portal: roots queued earlier in the same
// poll (accepted but not yet stored) resolve as thread roots.
func (tc *TwitterClient) deliverFeedPostBatch(ctx context.Context, portal *bridgev2.Portal, post *feed.Post, filtered []*feed.Post, seed, resumed bool, stopBefore string, queued map[string]networkid.MessageID, retryOrigin ...string) bool {
	origin := ""
	if len(retryOrigin) > 0 {
		origin = retryOrigin[0]
	}
	// Explicit retry work must flow even if a later successful post
	// advanced this portal's watermark past it.
	fm := feedMetaOf(portal)
	isRetry := postIDInRetryLocked(&tc.feedVarsLock, fm, post.ID)
	if len(filtered) == 0 {
		// Intentionally filtered: settled. If this was recorded
		// retry work, the room no longer wants it -- clear and
		// persist so the poller stops reselecting it every poll.
		// Ordinary filtered posts change nothing and write nothing.
		if isRetry && clearRetryLocked(&tc.feedVarsLock, fm, post.ID) {
			withFeedVarsLock(&tc.feedVarsLock, func() { _ = portal.Save(ctx) })
		}
		return true
	}
	// Resumed-gap delivery: posts belong to an older gap whose live
	// watermark already advanced past them. Checking against the live
	// watermark would discard every one. Check against the ORIGINAL
	// stop watermark instead; bridgev2's (receiver, scoped-ID) dedup
	// makes re-delivery of already-sent posts a no-op. The live
	// watermark stays monotonic and is only advanced below.
	live := watermarkOf(&tc.feedVarsLock, fm)
	if fm != nil && !seed && !isRetry && deliverGuardBlocks(post.ID, live, resumed, stopBefore) {
		// Already delivered: the post itself is settled, but its like
		// state is not. Reconcile so a like/unlike made on x.com shows
		// up here (Keith: unliked on web, heart stayed in Beeper).
		tc.syncFeedLikeState(ctx, portal, post)
		return true // already settled by an earlier delivery
	}
	converted, err := tc.convertFeedPostInBatch(ctx, portal, tc.feedIntent(), post, queued)
	if err != nil {
		zerolog.Ctx(ctx).Error().Err(err).Str("tweet_id", post.ID).Msg("Failed to convert feed post for poll delivery; recording for retry next poll")
		// Retry work (RetryIDs) survives scan completion and is
		// re-fetched by resumed polls. A permanently poison conversion
		// retries once per poll interval with loud logs -- bounded and
		// visible, and the rest of the feed is not held hostage.
		tc.recordFeedConversionFailure(ctx, portal, post.ID, origin)
		return false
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
		tc.recordFeedConversionFailure(ctx, portal, post.ID, origin)
		return false
	}
	if fm != nil {
		cleared := clearRetryLocked(&tc.feedVarsLock, fm, post.ID)
		advanced := commitWatermark(&tc.feedVarsLock, fm, post.ID)
		// Record the effective author as seen in this room BEFORE
		// the persist below, so the saved metadata carries it.
		effAuthorID := post.EffectiveAuthor().AuthorID
		if fm2 := feedMetaOf(portal); fm2 != nil && effAuthorID != "" {
			withFeedVarsLock(&tc.feedVarsLock, func() { recordSeenAuthorLocked(fm2, effAuthorID) })
		}
		// Persist when either state changed: a cleared retry below
		// the watermark advances nothing, and losing the clear on
		// restart would resurrect it forever.
		if cleared || advanced {
			withFeedVarsLock(&tc.feedVarsLock, func() { _ = portal.Save(ctx) })
		}
	}
	if queued != nil {
		queued[post.ID] = feedMessageID(string(portal.PortalKey.ID), post.ID)
	}
	if !seed {
		// Queue order is preserved, so the reaction lands after the
		// message it annotates. Seed is skipped on purpose: a fresh
		// room would otherwise get hearts for every historical post
		// the login had ever liked.
		tc.syncFeedLikeState(ctx, portal, post)
	}
	return true
}

// recordFeedConversionFailure persists the lowest failed post ID as
// the portal's pending stop boundary, so the next poll resumes at or
// below it instead of skipping past it via the live watermark.
func (tc *TwitterClient) recordFeedConversionFailure(ctx context.Context, portal *bridgev2.Portal, postID string, origins ...string) {
	fm := feedMetaOf(portal)
	if fm == nil {
		return
	}
	// RetryIDs persist independently of scan completion (the pending
	// stop alone doesn't identify retry work); the pending stop also
	// bounds the resumed fetch so the retried post is re-fetched.
	// The origin is the cursor that fetched the containing page --
	// resuming from a bottom cursor below the post could never
	// re-fetch it.
	origin := ""
	if len(origins) > 0 {
		origin = origins[0]
	}
	recordRetryLocked(&tc.feedVarsLock, fm, postID, origin)
	// Deliberately do NOT touch PendingStopBefore/PendingCursor:
	// an active catch-up gap owns that boundary. Setting it to the
	// failed ID (especially replacing an empty stop) would make
	// the next poll stop early and skip the gap's older posts.
	// Retry scans recover from RetryIDs + origins instead.
	withFeedVarsLock(&tc.feedVarsLock, func() { _ = portal.Save(ctx) })
}

func fmIsRetry(portal *bridgev2.Portal, postID string) bool {
	return postIDInRetry(feedMetaOf(portal), postID)
}

func padTweetID(id string) string {
	if len(id) >= 20 {
		return id
	}
	return strings.Repeat("0", 20-len(id)) + id
}

func compareTweetIDs(a, b string) int {
	return strings.Compare(padTweetID(a), padTweetID(b))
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
	breakouts, breakoutErr := tc.feedBreakoutPortals(ce.Ctx)
	var b strings.Builder
	b.WriteString("**X feed status**\n\n")
	b.WriteString(fmt.Sprintf("* Home room: `%s`\n", home.PortalKey.ID))
	if fm != nil {
		b.WriteString(fmt.Sprintf("* Last tweet: `%s`\n", emptyDash(watermarkOf(&tc.feedVarsLock, fm))))
		if le := lastErrorOf(&tc.feedVarsLock, fm); le != "" {
			b.WriteString(fmt.Sprintf("* Last error: %s\n", le))
		}
	}
	if breakoutErr != nil {
		b.WriteString("* Breakout rooms: unavailable (lookup failed)\n")
	} else {
		b.WriteString(fmt.Sprintf("* Breakout rooms: %d\n", len(breakouts)))
	}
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
	tc.feedPollLock.Lock()
	disconnected := tc.feedPollDisconnected
	tc.feedPollLock.Unlock()
	if disconnected {
		ce.Reply("Feed poller rejected: this login is currently disconnected. Reconnect (the poller starts on connect), then use `feed enable` if needed.")
		return
	}
	ce.Reply("Feed poller started. The **feed - followers** and **feed - for you** rooms will appear shortly.")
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
	ce.Reply("Breakout room created for **@%s** (`%s`). Posts by this author will appear here as well as in feed - followers.", screenNameOrID(screenName, authorID), portal.PortalKey.ID)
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
	tc.warmFeedAuthorCache(ctx, page.Posts)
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
		secs, okSecs := parsePollIntervalValue(value)
		if !okSecs {
			ce.Reply("`poll_interval` expects a positive number of seconds (max %d).", maxPollIntervalSecs)
			return
		}
		v.PollIntervalSecs = secs
		// Do NOT call feedPollInterval() here: it re-enters feedVariables
		// and would deadlock on feedVarsLock (held above). Report the
		// saved value and the connector default computed lock-free.
		ce.Reply("Poll interval set to %ds (applies from the next poll cycle; connector config default is %ds).", secs, connectorFeedPollDefaultSecs(tc.connector.Config.Feed.PollIntervalSecs))
		// feedVarsLock is held by this handler for the whole switch,
		// so this save marshals under the same lock that guards
		// RetryOrigins (no withFeedVarsLock: it would deadlock).
		if err := home.Save(ce.Ctx); err != nil {
			ce.Reply("Saved in memory but failed to persist: %v", err)
			return
		}
		return
	default:
		ce.Reply("Unknown key `%s`. Keys: blocked_users, blocked_keywords, include_replies, include_reposts, only_followed, poll_interval.", key)
		return
	}
	// Held-lock save (see poll_interval note above).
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
	// `feed vars --room @user|home` shows that room's variables (the
	// same selector `feed set` accepts); plain `feed vars` shows home.
	if len(ce.Args) >= 3 && strings.EqualFold(ce.Args[1], "--room") {
		roomSel := strings.ToLower(ce.Args[2])
		if roomSel != "home" {
			home, err = tc.resolveFeedBreakoutPortal(ce.Ctx, roomSel)
			if err != nil {
				ce.Reply("Breakout room %q not found: %v", roomSel, err)
				return
			}
		}
	}
	v := tc.feedVariables(home)
	var b strings.Builder
	b.WriteString(fmt.Sprintf("**X %s room variables**\n\n", home.PortalKey.ID))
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

// feedLikeDelta decides whether the room's heart must be added or
// removed to match X's viewer-liked state. Unknown state (nil) and
// already-matching states produce no work.
func feedLikeDelta(viewerLiked *bool, hasReaction bool) (add, remove bool) {
	if viewerLiked == nil || *viewerLiked == hasReaction {
		return false, false
	}
	return *viewerLiked, !*viewerLiked
}

// syncFeedLikeState mirrors X-side like changes into the room: a post
// liked on x.com gains the heart here, one unliked there loses it.
// Only the login's own reaction is reconciled (bridgev2 keys reactions
// by message+sender+emoji), so other senders' reactions are never
// touched, and an unchanged state emits nothing.
func (tc *TwitterClient) syncFeedLikeState(ctx context.Context, portal *bridgev2.Portal, post *feed.Post) {
	if post == nil || post.ViewerLiked == nil || tc.connector == nil || tc.connector.br == nil {
		return
	}
	ownID := tc.client.GetCurrentUserID()
	if ownID == "" {
		return
	}
	msgID := feedMessageID(string(portal.PortalKey.ID), post.ID)
	existing, err := tc.connector.br.DB.Reaction.GetAllToMessageBySender(ctx, portal.PortalKey.Receiver, msgID, MakeUserID(ownID))
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Str("tweet_id", post.ID).Msg("Failed to read own like state for feed post")
		return
	}
	hasLike := false
	for _, r := range existing {
		emoji := r.Emoji
		if emoji == "" {
			emoji = string(r.EmojiID)
		}
		if isLikeEmoji(emoji) {
			hasLike = true
			break
		}
	}
	add, remove := feedLikeDelta(post.ViewerLiked, hasLike)
	if !add && !remove {
		return
	}
	evtType := bridgev2.RemoteEventReaction
	if remove {
		evtType = bridgev2.RemoteEventReactionRemove
	}
	const like = "\u2764\ufe0f"
	res := tc.userLogin.QueueRemoteEvent(&simplevent.Reaction{
		EventMeta: simplevent.EventMeta{
			Type:      evtType,
			PortalKey: portal.PortalKey,
			Sender:    tc.MakeEventSender(ownID),
			Timestamp: time.Now(),
		},
		EmojiID:       networkid.EmojiID(like),
		Emoji:         like,
		TargetMessage: msgID,
	})
	if !res.Success {
		zerolog.Ctx(ctx).Warn().
			Str("tweet_id", post.ID).
			Bool("remove", remove).
			Msg("Like-state sync event rejected by bridgev2")
		return
	}
	zerolog.Ctx(ctx).Debug().
		Str("tweet_id", post.ID).
		Bool("added", add).
		Bool("removed", remove).
		Msg("Synced like state from X")
}
