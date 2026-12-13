// mautrix-twitter - A Matrix-Twitter puppeting bridge.
// Copyright (C) 2025 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"crypto/ecdh"
	"crypto/rand"
	"sort"
	"time"

	"go.mau.fi/util/exerrors"
	"go.mau.fi/util/random"
	"maunium.net/go/mautrix/bridgev2/database"

	"go.mau.fi/mautrix-twitter/pkg/feed"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

func (tc *TwitterConnector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{
		Reaction: nil,
		Portal: func() any {
			return &PortalMetadata{}
		},
		Message: func() any {
			return &MessageMetadata{}
		},
		Ghost: nil,
		UserLogin: func() any {
			return &UserLoginMetadata{}
		},
	}
}

// PortalMetadata stores per-conversation data in the portal.
type PortalMetadata struct {
	// Encryption keys for XChat messages, keyed by keyVersion
	ConversationKeys         map[string]*ConversationKeyData `json:"conversation_keys,omitempty"`
	ConversationKeysNotForUs map[string]string               `json:"conversation_keys_not_for_us,omitempty"`

	// Server token for XChat API
	ConversationToken string `json:"conversation_token,omitempty"`
	XChatTrusted      *bool  `json:"xchat_trusted,omitempty"`
	// Key versions that already got an "unable to decrypt" notice in this chat.
	UndecryptableKeyVersions []string `json:"undecryptable_key_versions,omitempty"`
	// Sequence ID of the newest disappearing timer change or message whose timer was applied to the portal
	DisappearTimerSequenceID string `json:"disappear_timer_sequence_id,omitempty"`

	// Feed is set only on feed portals (home timeline mirror and per-author
	// breakout rooms). See pkg/feed and feedportal.go.
	Feed *FeedPortalMetadata `json:"feed,omitempty"`
}

// FeedPortalMetadata is stored on feed portals: room variables plus poll
// state. Kept separate from DM fields so feed portals never look like
// XChat conversations.

// seenAuthorCap bounds per-room seen-author tracking (most recent
// wins). Feed rooms converge toward a few hundred active authors;
// the member list stays partial regardless, so pruning only trims
// reconciliation work, never ejects anyone.
const seenAuthorCap = 512

// recordSeenAuthorLocked adds authorID to the room's seen set under
// the feed lock (callers hold feedVarsLock). Most-recent-first.
func recordSeenAuthorLocked(fm *FeedPortalMetadata, authorID string) {
	if fm == nil || authorID == "" {
		return
	}
	for i, id := range fm.SeenAuthors {
		if id == authorID {
			if i > 0 {
				copy(fm.SeenAuthors[1:i+1], fm.SeenAuthors[:i])
				fm.SeenAuthors[0] = authorID
			}
			return
		}
	}
	fm.SeenAuthors = append([]string{authorID}, fm.SeenAuthors...)
	if len(fm.SeenAuthors) > seenAuthorCap {
		fm.SeenAuthors = fm.SeenAuthors[:seenAuthorCap]
	}
}

type FeedPortalMetadata struct {
	// Kind: "home" or "author".
	Kind string `json:"kind,omitempty"`
	// AuthorID is set for breakout rooms (the broken-out author's user id).
	AuthorID string `json:"author_id,omitempty"`

	// Variables are the per-room filters (blocked users etc.), edited from
	// the management room via `feed set ...`.
	Variables *feed.Variables `json:"variables,omitempty"`

	// Poll state: newest tweet id delivered, and the last bottom cursor
	// used for scroll backfill continuity.
	LastTweetID      string `json:"last_tweet_id,omitempty"`
	LastBottomCursor string `json:"last_bottom_cursor,omitempty"`
	// Pending catch-up: an interrupted multi-page poll gap. While set,
	// polls resume from PendingCursor toward PendingStopBefore instead
	// of starting at the head. Cleared when the gap is covered.
	PendingCursor     string `json:"pending_cursor,omitempty"`
	PendingStopBefore string `json:"pending_stop_before,omitempty"`
	// PendingActive marks an in-flight catch-up even when both
	// fields are empty (capped first seed: origin "" + stop "").
	// Without it a restart cannot distinguish "seed in progress"
	// from "no pending scan" and skips the pages below window 1.
	PendingActive bool `json:"pending_active,omitempty"`
	// SeenAuthors tracks author IDs actually delivered to this room
	// (bounded, most-recent-first; pruned to seenAuthorCap). feedChatInfo
	// lists ONLY these as members — the global user cache also holds
	// DM contacts who must never appear in a feed room roster.
	SeenAuthors []string `json:"seen_authors,omitempty"`

	// BreakoutCheckpoint records a missed breakout range (lookup
	// failure / roomless) to replay on a later healthy poll: the
	// inclusive ID range [FromID, ToID] plus the timeline cursor to
	// resume fetching it. Cleared only after the range has actually
	// been delivered to ready breakouts -- home advancing past the
	// range must never mark a breakout's missed copy complete.
	BreakoutCheckpoint *BreakoutCheckpoint `json:"breakout_checkpoint,omitempty"`

	// RetryIDs are posts whose delivery was rejected (conversion or
	// synchronous queue failure) and must be retried independent of
	// scan completion. Cleared only after acceptance. Sorted.
	RetryIDs []string `json:"retry_ids,omitempty"`

	// RetryOrigins maps each retry ID to the timeline cursor that
	// fetched the page containing it, so retries can resume from a
	// page that can actually contain them (never at/below them).
	RetryOrigins map[string]string `json:"retry_origins,omitempty"`

	// RetryGenerations bumps on every capture (recordRetryOrigin),
	// including same-origin recaptures. Continuation writes are
	// guarded by the generation the scan started from, so a stale
	// scan cannot overwrite a fresher capture.
	RetryGenerations map[string]uint64 `json:"-"`
	// LastError records the most recent poll/fetch failure for `feed status`.
	LastError string `json:"last_error,omitempty"`
	// LastErrorRev bumps on every setLastError; backfill
	// completion clears only if the revision is unchanged
	// since its fetch started (identical text still counts
	// as a newer failure).
	LastErrorRev uint64 `json:"-"`
}

// CanUseXChat returns true if this conversation has encryption keys
// to use the XChat protocol. Independent of social trust status.
func (m *PortalMetadata) CanUseXChat() bool {
	return m != nil && len(m.ConversationKeys) > 0
}

// IsXChatConversation returns true when the conversation has been observed on
// XChat. Plaintext XChat conversations have a token but no conversation keys.
func (m *PortalMetadata) IsXChatConversation() bool {
	return m != nil && (m.ConversationToken != "" || len(m.ConversationKeys) > 0)
}

// CanBackfillXChat returns true when the conversation has been observed on
// XChat. Unlike interactive actions, history fetches can bootstrap a missing
// conversation key from the key-change events returned with the page.
func (m *PortalMetadata) CanBackfillXChat() bool {
	return m.IsXChatConversation()
}

type UserLoginMetadata struct {
	Cookies           string                      `json:"cookies"`
	SecretKey         string                      `json:"secret_key,omitempty"`
	SigningKey        string                      `json:"signing_key,omitempty"`
	SigningKeyVersion string                      `json:"signing_key_version,omitempty"`
	PushKeys          *PushKeys                   `json:"push_keys,omitempty"`
	BrowserHeaders    *twittermeow.BrowserHeaders `json:"browser_headers,omitempty"`

	Session            *twittermeow.CachedSession `json:"session,omitempty"`
	MaxUserSequenceID  string                     `json:"max_user_sequence_id,omitempty"` // Last processed sequence ID for incremental inbox fetching
	MessagePullVersion *int                       `json:"message_pull_version,omitempty"`
	XChatInboxCursor   *XChatInboxCursorData      `json:"xchat_inbox_cursor,omitempty"` // Next inbox page to import when a full sync is in progress
	XChatFailedEvents  map[string]string          `json:"xchat_failed_events,omitempty"`

	PinnedConversationIDs         []string `json:"pinned_conversation_ids,omitempty"`
	PinnedConversationsSequenceID string   `json:"pinned_conversations_sequence_id,omitempty"`

	// Migration tracking fields
	MigratedAt           *time.Time `json:"migrated_at,omitempty"`            // When encryption keys were first obtained via migration
	PendingEncryptedSync bool       `json:"pending_encrypted_sync,omitempty"` // True if encrypted rooms need full backfill after migration
}

type XChatInboxCursorData struct {
	MaxLocalSequenceID string `json:"max_local_sequence_id,omitempty"`

	CursorID        string `json:"cursor_id,omitempty"`
	GraphSnapshotID string `json:"graph_snapshot_id,omitempty"`
}

// ConversationKeyData stores a conversation encryption key.
// Stored in PortalMetadata.ConversationKeys, keyed by keyVersion.
type ConversationKeyData struct {
	KeyVersion string     `json:"key_version"`
	Key        []byte     `json:"key"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
}

type MessageMetadata struct {
	EditCount        int    `json:"edit_count,omitempty"`
	XChatClientMsgID string `json:"xchat_client_msg_id,omitempty"` // UUID/txn id for locally-sent messages
	LastXChatEditID  string `json:"last_xchat_edit_id,omitempty"`

	Notice *XChatNoticeMetadata `json:"notice,omitempty"`
	// ReplacedNotice is set when a notice was edited into the real message, so the Matrix event
	// content (which still holds the notice) isn't used for reply quotes.
	ReplacedNotice bool `json:"replaced_notice,omitempty"`
}

// XChatNoticeMetadata describes a message bridged as a notice, so replies and redeliveries can handle it.
type XChatNoticeMetadata struct {
	Type       types.MessageNoticeType  `json:"type"`
	SenderID   string                   `json:"sender_id,omitempty"`
	KeyVersion string                   `json:"key_version,omitempty"`
	CallCard   *payload.ReplyAVCallCard `json:"call_card,omitempty"`
}

func (m *MessageMetadata) CopyFrom(other any) {
	o, ok := other.(*MessageMetadata)
	if !ok || o == nil || m == nil {
		return
	}
	if o.EditCount > m.EditCount {
		m.EditCount = o.EditCount
	}
	if m.XChatClientMsgID == "" {
		m.XChatClientMsgID = o.XChatClientMsgID
	}
	m.LastXChatEditID = maxXChatSequenceID(m.LastXChatEditID, o.LastXChatEditID)
	if m.Notice == nil {
		m.Notice = o.Notice
	}
	m.ReplacedNotice = m.ReplacedNotice || o.ReplacedNotice
}

type PushKeys struct {
	P256DH  []byte `json:"p256dh"`
	Auth    []byte `json:"auth"`
	Private []byte `json:"private"`
}

func (m *UserLoginMetadata) GeneratePushKeys() {
	privateKey := exerrors.Must(ecdh.P256().GenerateKey(rand.Reader))
	m.PushKeys = &PushKeys{
		P256DH:  privateKey.Public().(*ecdh.PublicKey).Bytes(),
		Auth:    random.Bytes(16),
		Private: privateKey.Bytes(),
	}
}

// BreakoutCheckpoint is a missed breakout delivery range awaiting replay.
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
