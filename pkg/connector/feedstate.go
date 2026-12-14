// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Feed delivery state machine: retry sets, breakout checkpoints, and
// the locked metadata helpers the poller uses. Split out of dbmeta.go
// (upstream-owned bridge metadata) so rebases touch this file rarely.
package connector

import (
	"sort"
)

type BreakoutCheckpoint struct {
	// FromID/ToID bound the missed posts (inclusive). Cursor resumes
	// the timeline fetch for the range on the next healthy poll.
	FromID string `json:"from_id,omitempty"`
	ToID   string `json:"to_id,omitempty"`
	Cursor string `json:"cursor,omitempty"`
	// DeliveredTo tracks replay progress: posts <= DeliveredTo have
	// been queued to ready breakouts during replay.
	DeliveredTo string `json:"delivered_to,omitempty"`
	// Covered is set once a replay scan reached the lower boundary
	// (FromID or below), proving the whole range was fetched.
	Covered bool `json:"covered,omitempty"`

	// Unsettled lists in-range posts that a replay scan fetched but
	// no ready breakout accepted yet. DeliveredTo only advances over
	// the settled prefix (lowest unsettled ID bounds it).
	Unsettled []string `json:"unsettled,omitempty"`
}

// needsReplay is true while the missed range has not been fully
// covered by a replay scan AND settled. DeliveredTo alone is not
// enough: a partial scan (error/cap) can deliver the top of the
// range while the bottom was never fetched, and an accepted post
// above an unsettled one must not look complete. Coverage is
// recorded separately (Covered) once a scan reaches the lower
// boundary, and Unsettled tracks fetched-but-unaccepted posts; the
// checkpoint clears only when both hold (see settle).
func (cp *BreakoutCheckpoint) needsReplay() bool {
	return cp != nil && cp.ToID != "" && (!cp.Covered || len(cp.Unsettled) > 0 || compareTweetIDs(cp.ToID, cp.DeliveredTo) > 0)
}

// coversRange reports whether a scan whose oldest fetched post is
// stopID has covered this checkpoint's lower boundary.
func (cp *BreakoutCheckpoint) coversRange(stopID string) bool {
	return cp != nil && (stopID == "" || compareTweetIDs(stopID, cp.FromID) <= 0)
}

// recordRetry adds a rejected post ID to the retry set (deduped, sorted).
func recordRetry(fm *FeedPortalMetadata, id string) {
	if fm == nil || id == "" {
		return
	}
	for _, existing := range fm.RetryIDs {
		if existing == id {
			return
		}
	}
	fm.RetryIDs = append(fm.RetryIDs, id)
	sort.Strings(fm.RetryIDs)
}

// clearRetry removes a post ID from the retry set after acceptance.
func clearRetry(fm *FeedPortalMetadata, id string) bool {
	if fm == nil || id == "" {
		return false
	}
	removed := false
	out := fm.RetryIDs[:0]
	for _, existing := range fm.RetryIDs {
		if existing != id {
			out = append(out, existing)
		} else {
			removed = true
		}
	}
	fm.RetryIDs = out
	if fm.RetryOrigins != nil {
		delete(fm.RetryOrigins, id)
		if len(fm.RetryOrigins) == 0 {
			fm.RetryOrigins = nil
		}
	}
	if fm.RetryGenerations != nil {
		delete(fm.RetryGenerations, id)
		if len(fm.RetryGenerations) == 0 {
			fm.RetryGenerations = nil
		}
	}
	return removed
}

func (fm *FeedPortalMetadata) retryPending() bool {
	return fm != nil && len(fm.RetryIDs) > 0
}

func (cp *BreakoutCheckpoint) markDelivered(id string) {
	if cp != nil && compareTweetIDs(id, cp.DeliveredTo) > 0 {
		cp.DeliveredTo = id
	}
}

// contains reports whether id falls inside the checkpoint range.
func (cp *BreakoutCheckpoint) contains(id string) bool {
	return cp != nil && cp.FromID != "" && compareTweetIDs(id, cp.FromID) >= 0 && compareTweetIDs(id, cp.ToID) <= 0
}

// addUnsettled records fetched in-range posts as not yet settled.
func (cp *BreakoutCheckpoint) addUnsettled(ids ...string) {
	if cp == nil {
		return
	}
	seen := make(map[string]bool, len(cp.Unsettled))
	for _, id := range cp.Unsettled {
		seen[id] = true
	}
	for _, id := range ids {
		if id == "" || seen[id] || !cp.contains(id) {
			continue
		}
		cp.Unsettled = append(cp.Unsettled, id)
		seen[id] = true
	}
	sort.Strings(cp.Unsettled)
}

// settle marks one in-range post settled and advances DeliveredTo
// only across the settled prefix (bounded by the lowest unsettled).
func (cp *BreakoutCheckpoint) settle(id string) {
	if cp == nil || id == "" || !cp.contains(id) {
		return
	}
	out := cp.Unsettled[:0]
	for _, existing := range cp.Unsettled {
		if existing != id {
			out = append(out, existing)
		}
	}
	cp.Unsettled = out
	prefix := ""
	// DeliveredTo is the highest ID such that every in-range post up
	// to it has settled. Posts are settled when absent from
	// Unsettled; the next unsettled ID bounds the prefix.
	if len(cp.Unsettled) == 0 {
		if cp.Covered {
			prefix = cp.ToID
		} else {
			// Not covered yet: only claim progress up to this post if
			// it is below every unsettled (none) -- conservative:
			// keep DeliveredTo at the settled post itself.
			prefix = id
		}
	} else {
		// Prefix runs up to just below the lowest unsettled ID; the
		// best provable settled boundary is the highest settled ID
		// below it. Track via max settled below the bound.
		bound := cp.Unsettled[0]
		prefix = cp.DeliveredTo
		if id != "" && compareTweetIDs(id, bound) < 0 && compareTweetIDs(id, prefix) > 0 {
			prefix = id
		}
	}
	if compareTweetIDs(prefix, cp.DeliveredTo) > 0 {
		cp.DeliveredTo = prefix
	}
}

// extend grows the checkpoint range to [oldest, newest] from a new
// missed segment fetched at originCursor. Extending newer-ward
// rebases the origin (the old cursor points below the new posts)
// and invalidates coverage/delivery recorded for the old bounds.
func (cp *BreakoutCheckpoint) extend(oldest, newest, originCursor string, unsettled []string) {
	if cp == nil {
		return
	}
	if oldest != "" && (cp.FromID == "" || compareTweetIDs(oldest, cp.FromID) < 0) {
		cp.FromID = oldest
		cp.Covered = false
	}
	if newest != "" && compareTweetIDs(newest, cp.ToID) > 0 {
		// Range grew newer-ward: the saved origin/cursor may point
		// below the new posts, so replay must restart from this
		// segment's origin, and old coverage/delivery no longer
		// proves the enlarged bounds. An empty originCursor means
		// "fetch from the head" and must rebase too -- keeping a
		// stale B1 cursor would start replay below the new posts.
		cp.Cursor = originCursor
		cp.Covered = false
		cp.DeliveredTo = ""
		cp.Unsettled = nil
		cp.ToID = newest
	}
	if cp.ToID == "" {
		cp.ToID = newest
	}
	cp.addUnsettled(unsettled...)
}

// retryGenerationOf returns the capture generation for a retry ID.
func retryGenerationOf(fm *FeedPortalMetadata, id string) uint64 {
	if fm == nil || fm.RetryGenerations == nil {
		return 0
	}
	return fm.RetryGenerations[id]
}

// recordRetryOrigin adds a rejected post ID with the cursor of the
// page that contained it (deduped, sorted).
func recordRetryOrigin(fm *FeedPortalMetadata, id, origin string) {
	if fm == nil || id == "" {
		return
	}
	found := false
	for _, existing := range fm.RetryIDs {
		if existing == id {
			found = true
			break
		}
	}
	if !found {
		fm.RetryIDs = append(fm.RetryIDs, id)
		sort.Strings(fm.RetryIDs)
	}
	if fm.RetryOrigins == nil {
		fm.RetryOrigins = make(map[string]string)
	}
	// Always write: "" is a real origin (the head page). Skipping
	// it would leave a stale continuation cursor that can never
	// reach a post recaptured at the head.
	fm.RetryOrigins[id] = origin
	if fm.RetryGenerations == nil {
		fm.RetryGenerations = make(map[string]uint64)
	}
	fm.RetryGenerations[id]++
}

// recordRetryContinuation advances a retry's origin to the bottom
// cursor of a capped scan that fetched toward it but stopped
// before reaching it. An exhausted scan (empty bottom) clears the
// retry: no cursor can reach the target anymore.
func recordRetryContinuation(fm *FeedPortalMetadata, id, bottomCursor string) {
	if fm == nil || id == "" {
		return
	}
	if bottomCursor == "" {
		clearRetry(fm, id)
		return
	}
	if !postIDInRetry(fm, id) {
		return
	}
	if fm.RetryOrigins == nil {
		fm.RetryOrigins = make(map[string]string)
	}
	fm.RetryOrigins[id] = bottomCursor
}

// recordRetryContinuationLocked is recordRetryContinuation under
// the shared lock (poll continuations race backfill retry writes).
func recordRetryContinuationLocked(locker retryLocker, fm *FeedPortalMetadata, id, bottomCursor string) {
	if fm == nil || id == "" {
		return
	}
	locker.Lock()
	defer locker.Unlock()
	recordRetryContinuation(fm, id, bottomCursor)
}

// recordRetryContinuationGuarded advances a retry origin only
// when neither origin nor capture generation changed since the
// scan started; a fresher capture always wins.
func recordRetryContinuationGuarded(fm *FeedPortalMetadata, id string, generation uint64, expectedOrigin, bottomCursor string) {
	if fm == nil || id == "" {
		return
	}
	if !postIDInRetry(fm, id) {
		return
	}
	if retryGenerationOf(fm, id) != generation {
		return
	}
	if retryOriginOf(fm, id) != expectedOrigin {
		return
	}
	if bottomCursor == "" {
		clearRetry(fm, id)
		return
	}
	recordRetryContinuation(fm, id, bottomCursor)
}

// retireUnreachedRetries clears retry IDs a terminal (exhausted)
// scan from their valid origin did not find (e.g. deleted posts),
// keeping found IDs and all non-terminal outcomes untouched.
func retireUnreachedRetries(fm *FeedPortalMetadata, found map[string]bool, scanOrigin string, reason pollStopReason) {
	if fm == nil || reason != stopExhausted {
		return
	}
	for _, id := range append([]string(nil), fm.RetryIDs...) {
		if found[id] {
			continue
		}
		if retryOriginOf(fm, id) != scanOrigin {
			continue
		}
		clearRetry(fm, id)
	}
}

// recordRetryContinuationGuardedLocked is the guarded
// continuation under the shared retry lock.
func recordRetryContinuationGuardedLocked(locker retryLocker, fm *FeedPortalMetadata, id string, generation uint64, expectedOrigin, bottomCursor string) {
	if fm == nil || id == "" {
		return
	}
	locker.Lock()
	defer locker.Unlock()
	recordRetryContinuationGuarded(fm, id, generation, expectedOrigin, bottomCursor)
}

// retireUnreachedRetriesLocked is the locked terminal-scan
// retirement.
func retireUnreachedRetriesLocked(locker retryLocker, fm *FeedPortalMetadata, found map[string]bool, scanOrigin string, reason pollStopReason) {
	if fm == nil {
		return
	}
	locker.Lock()
	defer locker.Unlock()
	retireUnreachedRetries(fm, found, scanOrigin, reason)
}

// retryGenerationsSnapshot copies generations under the lock.
func retryGenerationsSnapshot(locker retryLocker, fm *FeedPortalMetadata) map[string]uint64 {
	out := make(map[string]uint64)
	if fm == nil {
		return out
	}
	locker.Lock()
	defer locker.Unlock()
	for id, gen := range fm.RetryGenerations {
		out[id] = gen
	}
	return out
}

// withFeedVarsLock runs fn while holding the shared feed lock.
// Portal Save marshals live metadata (RetryOrigins map included),
// so saves that can race poll/backfill retry writers must hold
// the same lock the writers use.
func withFeedVarsLock(locker retryLocker, fn func()) {
	locker.Lock()
	defer locker.Unlock()
	fn()
}

// matchesRange reports whether this checkpoint still represents the
// exact range + origin that produced a replay result.
func (cp *BreakoutCheckpoint) matchesRange(fromID, toID, cursor string) bool {
	return cp != nil && cp.FromID == fromID && cp.ToID == toID && cp.Cursor == cursor
}

// retryOriginOf returns the fetch cursor recorded for a retry ID.
func retryOriginOf(fm *FeedPortalMetadata, id string) string {
	if fm == nil || fm.RetryOrigins == nil {
		return ""
	}
	return fm.RetryOrigins[id]
}

// retryGroupsByOrigin groups retry IDs by their recorded origin cursor.
func retryGroupsByOrigin(fm *FeedPortalMetadata) map[string][]string {
	out := make(map[string][]string)
	if fm == nil {
		return out
	}
	for _, id := range fm.RetryIDs {
		origin := ""
		if fm.RetryOrigins != nil {
			origin = fm.RetryOrigins[id]
		}
		out[origin] = append(out[origin], id)
	}
	return out
}

// postIDInRetry reports whether id is recorded retry work.
func postIDInRetry(fm *FeedPortalMetadata, id string) bool {
	if fm == nil {
		return false
	}
	for _, existing := range fm.RetryIDs {
		if existing == id {
			return true
		}
	}
	return false
}

// lowestRetryID returns the lowest ID in a retry group (or "").
func lowestRetryID(ids []string) string {
	lowest := ""
	for _, id := range ids {
		if id == "" {
			continue
		}
		if lowest == "" || compareTweetIDs(id, lowest) < 0 {
			lowest = id
		}
	}
	return lowest
}

type retryLocker interface {
	Lock()
	Unlock()
}

// retrySnapshotLocked copies retry state under the shared lock.
func retrySnapshotLocked(locker retryLocker, fm *FeedPortalMetadata) *FeedPortalMetadata {
	out := &FeedPortalMetadata{}
	if fm == nil {
		return out
	}
	locker.Lock()
	defer locker.Unlock()
	out.RetryIDs = append([]string(nil), fm.RetryIDs...)
	if fm.RetryOrigins != nil {
		out.RetryOrigins = make(map[string]string, len(fm.RetryOrigins))
		for k, v := range fm.RetryOrigins {
			out.RetryOrigins[k] = v
		}
	}
	if fm.RetryGenerations != nil {
		out.RetryGenerations = make(map[string]uint64, len(fm.RetryGenerations))
		for k, v := range fm.RetryGenerations {
			out.RetryGenerations[k] = v
		}
	}
	return out
}

// recordRetryLocked adds retry work under the shared lock; reports
// whether the ID/origin state actually changed.
func recordRetryLocked(locker retryLocker, fm *FeedPortalMetadata, id, origin string) bool {
	if fm == nil || id == "" {
		return false
	}
	locker.Lock()
	defer locker.Unlock()
	before := len(fm.RetryIDs)
	hadOrigin := fm.RetryOrigins != nil && fm.RetryOrigins[id] != ""
	recordRetryOrigin(fm, id, origin)
	return len(fm.RetryIDs) != before || (origin != "" && !hadOrigin)
}

// clearRetryLocked removes retry work under the shared lock.
func clearRetryLocked(locker retryLocker, fm *FeedPortalMetadata, id string) bool {
	if fm == nil || id == "" {
		return false
	}
	locker.Lock()
	defer locker.Unlock()
	return clearRetry(fm, id)
}

// postIDInRetryLocked reports retry membership under the shared lock.
func postIDInRetryLocked(locker retryLocker, fm *FeedPortalMetadata, id string) bool {
	if fm == nil {
		return false
	}
	locker.Lock()
	defer locker.Unlock()
	return postIDInRetry(fm, id)
}

// retryOriginLocked reads a retry origin under the shared lock.
func retryOriginLocked(locker retryLocker, fm *FeedPortalMetadata, id string) string {
	if fm == nil {
		return ""
	}
	locker.Lock()
	defer locker.Unlock()
	return retryOriginOf(fm, id)
}

// lastErrorOf reads LastError under the shared lock.
func lastErrorOf(locker interface {
	Lock()
	Unlock()
}, fm *FeedPortalMetadata) string {
	if fm == nil {
		return ""
	}
	locker.Lock()
	defer locker.Unlock()
	return fm.LastError
}

// setLastError writes LastError under the shared lock.
func setLastError(locker interface {
	Lock()
	Unlock()
}, fm *FeedPortalMetadata, msg string) {
	if fm == nil {
		return
	}
	locker.Lock()
	defer locker.Unlock()
	fm.LastError = msg
	fm.LastErrorRev++
}

// errorRevisionLocked reads the error revision under the lock.
func errorRevisionLocked(locker retryLocker, fm *FeedPortalMetadata) uint64 {
	if fm == nil {
		return 0
	}
	locker.Lock()
	defer locker.Unlock()
	return fm.LastErrorRev
}

// clearLastErrorIfRevision clears LastError only if the revision
// still equals rev (no newer failure recorded since). Compare and
// clear under one lock acquisition.
func clearLastErrorIfRevision(locker retryLocker, fm *FeedPortalMetadata, rev uint64) bool {
	if fm == nil {
		return false
	}
	locker.Lock()
	defer locker.Unlock()
	if fm.LastErrorRev != rev || fm.LastError == "" {
		return false
	}
	fm.LastError = ""
	return true
}

// clearLastError clears LastError under the shared lock; reports
// whether it changed.
func clearLastError(locker interface {
	Lock()
	Unlock()
}, fm *FeedPortalMetadata) bool {
	if fm == nil {
		return false
	}
	locker.Lock()
	defer locker.Unlock()
	if fm.LastError == "" {
		return false
	}
	fm.LastError = ""
	return true
}
