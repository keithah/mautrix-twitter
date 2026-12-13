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
	LastTweetID   string `json:"last_tweet_id,omitempty"`
	LastBottomCursor string `json:"last_bottom_cursor,omitempty"`
	// Pending catch-up: an interrupted multi-page poll gap. While set,
	// polls resume from PendingCursor toward PendingStopBefore instead
	// of starting at the head. Cleared when the gap is covered.
	PendingCursor string `json:"pending_cursor,omitempty"`
	PendingStopBefore string `json:"pending_stop_before,omitempty"`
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
	// LastError records the most recent poll/fetch failure for `feed status`.
	LastError string `json:"last_error,omitempty"`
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
}

// needsReplay is true while the missed range has not been fully
// covered by a replay scan AND delivered. DeliveredTo reaching ToID
// alone is not enough: a partial scan (error/cap) can deliver the
// top of the range while the bottom was never fetched. Coverage is
// recorded separately (Covered) once a scan reaches the lower
// boundary; the checkpoint clears only when both hold.
func (cp *BreakoutCheckpoint) needsReplay() bool {
	return cp != nil && cp.ToID != "" && (!cp.Covered || compareTweetIDs(cp.ToID, cp.DeliveredTo) > 0)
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
func clearRetry(fm *FeedPortalMetadata, id string) {
	if fm == nil || id == "" {
		return
	}
	out := fm.RetryIDs[:0]
	for _, existing := range fm.RetryIDs {
		if existing != id {
			out = append(out, existing)
		}
	}
	fm.RetryIDs = out
}

func (fm *FeedPortalMetadata) retryPending() bool {
	return fm != nil && len(fm.RetryIDs) > 0
}

func (cp *BreakoutCheckpoint) markDelivered(id string) {
	if cp != nil && compareTweetIDs(id, cp.DeliveredTo) > 0 {
		cp.DeliveredTo = id
	}
}
