// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package connector

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"go.mau.fi/util/variationselector"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
)

// Feed write-back v1: text posts, in-thread replies, and heart likes
// from Beeper feed rooms sync to X as tweets. Media compose and
// edits/deletes of own tweets stay rejected (see handlematrix.go
// guards elsewhere). One attempt per send — no retry loops on a
// user's account.

// feedSendNotice builds the standard feed-writeback Matrix error
// with a user-visible notice.
func feedSendNotice(msg string) error {
	return bridgev2.WrapErrorInStatus(errors.New(msg)).
		WithMessage(msg).WithIsCertain(true).WithSendNotice(true).WithErrorAsMessage()
}

// feedWritebackConfig returns the configured queryIds for the three
// write operations (empty = client defaults).
func (tc *TwitterClient) feedWritebackConfig() (createQID, favQID, unfavQID string) {
	if tc.connector == nil {
		return "", "", ""
	}
	fc := &tc.connector.Config.Feed
	return fc.CreateTweetQueryID, fc.FavoriteTweetQueryID, fc.UnfavoriteTweetQueryID
}

// --- pure helpers (unit-tested) ---

// feedReplyTarget resolves where a feed-room send attaches on X.
// threadRoot wins (Beeper thread pane), then replyTo, else top-level.
func feedReplyTarget(portalID string, threadRootID, replyToID string) (replyToTweetID string, ok bool) {
	if threadRootID != "" {
		return bareTweetID(threadRootID), true
	}
	if replyToID != "" {
		return bareTweetID(replyToID), true
	}
	// Bare send: only the two mirror rooms may post top-level tweets.
	if _, mirror := feedKindOfPortal(portalID); mirror {
		return "", true
	}
	return "", false
}

// feedComposedText extracts the tweet text from a Matrix message
// body, stripping the bridge's own rendering decorations (they are
// for reading the mirror, not tweet content):
//   - a leading parent-quote block specific to this reply target
//     ("> " lines ending in the target's permalink or "Replying to <url>"),
//   - the trailing "(profile) (link)" URL line we append,
//   - a trailing "↷ Forwarded by …" line.
//
// Only decorations we can prove are ours are stripped; everything
// else passes through verbatim.
func feedComposedText(body, replyToTweetID string) string {
	text := strings.TrimSpace(body)
	// Leading parent-quote block (from parentQuoteLines).
	if strings.HasPrefix(text, "> ") || strings.HasPrefix(text, "Replying to ") {
		lines := strings.Split(text, "\n")
		i := 0
		for i < len(lines) {
			l := lines[i]
			if !strings.HasPrefix(l, "> ") && !strings.HasPrefix(l, "Replying to ") {
				break
			}
			i++
		}
		// Only strip if the block mentions the reply target (or is the
		// bare "Replying to <url>" fallback naming it).
		block := strings.Join(lines[:i], "\n")
		if replyToTweetID != "" && strings.Contains(block, replyToTweetID) {
			text = strings.TrimSpace(strings.Join(lines[i:], "\n"))
		}
	}
	// Trailing forwarded-by line.
	if idx := strings.LastIndex(text, "\n↷ Forwarded by "); idx >= 0 {
		text = strings.TrimSpace(text[:idx])
	}
	// Trailing "(profile) (link)" URL line: one or two x.com URLs.
	lines := strings.Split(text, "\n")
	if n := len(lines); n > 0 {
		last := strings.TrimSpace(lines[n-1])
		if isFeedURLLine(last) {
			text = strings.TrimSpace(strings.Join(lines[:n-1], "\n"))
		}
	}
	return text
}

var feedURLTokenRe = regexp.MustCompile(`^https://(www\.)?x\.com/\S+$`)

// isFeedURLLine reports whether a line consists solely of one or two
// x.com URLs (the decoration suffix we append: "<profile> <permalink>"
// or just "<permalink>").
func isFeedURLLine(line string) bool {
	fields := strings.Fields(line)
	if len(fields) == 0 || len(fields) > 2 {
		return false
	}
	for _, f := range fields {
		if !feedURLTokenRe.MatchString(f) {
			return false
		}
	}
	return true
}

// isLikeEmoji reports whether an emoji is X's like (red heart,
// U+2764 with or without U+FE0F variation selector).
func isLikeEmoji(emoji string) bool {
	q := variationselector.FullyQualify(emoji)
	return q == "\u2764\ufe0f" || emoji == "\u2764" || emoji == "\u2764\ufe0f"
}

// --- handlers ---

func (tc *TwitterClient) handleFeedMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	content := msg.Content
	if content.MsgType != event.MsgText && content.MsgType != event.MsgEmote {
		return nil, feedSendNotice("Media posting from feed rooms is not supported yet — text only for now.")
	}
	text := content.Body
	if content.Format == event.FormatHTML && content.FormattedBody != "" {
		text = tc.matrixParser.Parse(content.FormattedBody, format.NewContext(ctx))
	}
	if content.MsgType == event.MsgEmote {
		text = "/me " + text
	}

	threadRootID, replyToID := "", ""
	if msg.ThreadRoot != nil {
		threadRootID = string(msg.ThreadRoot.ID)
	}
	if msg.ReplyTo != nil {
		replyToID = string(msg.ReplyTo.ID)
	}
	replyToTweetID, ok := feedReplyTarget(string(msg.Portal.PortalKey.ID), threadRootID, replyToID)
	if !ok {
		return nil, feedSendNotice("This breakout room mirrors one author — reply to a post here, or post from a feed room.")
	}

	text = feedComposedText(text, replyToTweetID)
	if text == "" {
		return nil, feedSendNotice("Nothing to post — the message was empty once feed decorations were stripped.")
	}

	createQID, _, _ := tc.feedWritebackConfig()
	tweetID, err := tc.client.CreateTweet(ctx, createQID, text, replyToTweetID)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to post feed tweet")
		return nil, wrapTwitterMatrixError(err)
	}
	zerolog.Ctx(ctx).Info().
		Str("tweet_id", tweetID).Str("reply_to", replyToTweetID).
		Msg("Posted feed tweet")

	dbMsg := &database.Message{
		ID:        feedMessageID(string(msg.Portal.PortalKey.ID), tweetID),
		SenderID:  MakeUserID(ParseUserLoginID(tc.userLogin.ID)),
		Timestamp: time.Now(),
	}
	return &bridgev2.MatrixMessageResponse{DB: dbMsg}, nil
}

func (tc *TwitterClient) handleFeedMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (*database.Reaction, error) {
	emoji := msg.PreHandleResp.Emoji
	if emoji == "" && msg.Content != nil {
		emoji = msg.Content.RelatesTo.Key
	}
	if !isLikeEmoji(emoji) {
		return nil, feedSendNotice("Only \u2764\ufe0f likes sync to X from feed rooms.")
	}
	if msg.TargetMessage == nil {
		return nil, feedSendNotice("No post targeted — reaction dropped.")
	}
	tweetID := bareTweetID(string(msg.TargetMessage.ID))
	_, favQID, _ := tc.feedWritebackConfig()
	if err := tc.client.FavoriteTweet(ctx, favQID, tweetID); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Str("tweet_id", tweetID).Msg("Failed to favorite feed post")
		return nil, wrapTwitterMatrixError(err)
	}
	return &database.Reaction{}, nil
}

func (tc *TwitterClient) handleFeedMatrixReactionRemove(ctx context.Context, msg *bridgev2.MatrixReactionRemove) error {
	if msg.TargetReaction == nil {
		return nil
	}
	emoji := msg.TargetReaction.Emoji
	if emoji == "" {
		emoji = string(msg.TargetReaction.EmojiID)
	}
	if !isLikeEmoji(emoji) {
		// Non-❤️ reactions never reached X, so nothing to undo.
		return nil
	}
	tweetID := bareTweetID(string(msg.TargetReaction.MessageID))
	_, _, unfavQID := tc.feedWritebackConfig()
	if err := tc.client.UnfavoriteTweet(ctx, unfavQID, tweetID); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Str("tweet_id", tweetID).Msg("Failed to unfavorite feed post")
		return wrapTwitterMatrixError(err)
	}
	return nil
}
