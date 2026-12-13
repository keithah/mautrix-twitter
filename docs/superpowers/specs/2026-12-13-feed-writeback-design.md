# X feed write-back v1: posts, thread replies, likes from Beeper

Date: 2026-12-13
Status: proposed (scope chosen by agent default after clarify timeout; Keith: "id love to reply in threads, and post this way etc")
Branch: `feat/x-home-feed` (keithah/mautrix-twitter PR #1)
Builds on: `c1f11fe` (threading fix) + `25d707f` (screenshots)

## Goals

Feed rooms stop being read-only mirrors. From Beeper:

1. **Post** a top-level tweet from X Home (text only in v1).
2. **Reply in thread**: replying inside a Beeper thread pane (or replying
   to a feed post) posts a real X reply under that tweet.
3. **Like**: a ❤️ reaction on a feed post likes it on X; removing it
   unlikes. (X has exactly one reaction kind, so any other emoji is
   rejected with the existing notice.)

Explicitly out of v1: media attachments on composed posts/replies
(text-only compose; media later), edits/deletes of own tweets from
Beeper, retweets/quotes via UI, "For You" (algorithmic) feed (Keith:
"not worried about the 'for you' feed"), retroactive filter removal
of already-delivered posts.

## What exists today

- `HandleMatrixMessage` rejects all feed-portal sends (`handlematrix.go:134`).
- `HandleMatrixReaction` / `HandleMatrixReactionRemove` reject feed reactions.
- `feedCaps` (`capabilities.go:225`): `Reaction=Rejected`, `Thread=FullySupported`.
- No tweet-create client exists in `pkg/twittermeow` (only oEmbed preview +
  HomeLatestTimeline fetch). DM sending uses `SendEncryptedMessageOpts`
  (conversation-scoped) — wrong surface for tweets.

## Design

### New twittermeow GraphQL surface (`pkg/twittermeow/tweet.go`)

Three operations on the logged-in session, mirroring
`FetchHomeLatestTimelinePage`'s `makeAPIRequest` pattern (transaction
signing, JSON POST, config-held queryIds with code fallbacks — X rotates
operation ids, same rule as the timeline query):

- `CreateTweet(ctx, text string, replyToID string) (tweetID string, err error)`
  — `CreateTweet` mutation. Variables: `tweet_text`, and
  `reply: {in_reply_to_tweet_id, exclude_reply_user_ids: []}` when
  replying. Returns the new tweet's `rest_id` from
  `data.create_tweet.tweet_results.result.rest_id`.
- `FavoriteTweet(ctx, tweetID string) error` — `FavoriteTweet` mutation
  (`variables: {tweet_id}`).
- `UnfavoriteTweet(ctx, tweetID string) error` — `UnfavoriteTweet` mutation.

All three degrade like the timeline fetch: a stale queryId or 429 →
error surfaced as a Matrix send failure with notice, never a crash;
DM paths untouched. QueryIds live in the same `feed` config block
pattern (`tweet_query_ids` overrides) — actually simpler: constants in
code with config override keys `create_tweet_query_id`,
`favorite_tweet_query_id`, `unfavorite_tweet_query_id`, mirroring
`home_latest_timeline_query_id`.

**Phase 0 probe — DONE 2026-12-13** (docker01, login `5483482`).
QueryIds harvested from the community twitter-openapi placeholder
(fa0311; stale twikit-era candidates all 404'd): CreateTweet
`wR5Z_lEibLvkew3tF9w-Sg`, FavoriteTweet `lI07N6Otwv1PhnEgXILM7A`,
UnfavoriteTweet `ZYKSe-w7KEslx3JhSIk5LA`, DeleteTweet
`nxpZCY2K-I6QoFHAHeojFQ`. Live sequence executed end-to-end:
Favorite → `{"favorite_tweet":"Done"}`, Unfavorite → `Done`,
CreateTweet → created tweet `2132255454613197178` (author
@keithah, full tweet object with `rest_id`), DeleteTweet → ok.
Probe tweet deleted immediately after. Redacted shapes:
`pkg/twittermeow/testdata/writeback_probe.json`. The reply-variant
variables (`reply.in_reply_to_tweet_id`) were not separately probed —
standard shape, verified at implementation smoke.

### Connector (`pkg/connector/handlematrix.go`, `capabilities.go`)

Replace the feed reject-guards in exactly three handlers:

- **`HandleMatrixMessage`** (feed branch):
  - Text only: `MsgText`/`MsgEmote` pass; media msgtypes return the
    existing `ErrUnsupportedMessageType` path with a "media posting is
    not supported yet" notice (v1 honesty, not silent drop).
  - Target resolution from bridgev2's resolved relations on
    `msg` (`MatrixMessage.ThreadRoot`, `msg.ReplyTo` — both
    `*database.Message` already looked up by bridgev2):
    - Thread-pane reply: `msg.ThreadRoot` set → reply to the **root
      tweet** (strip portal scoping via `bareTweetID(msg.ThreadRoot.ID)`).
      This is the "reply in threads" Keith asked for: in Beeper you
      open the thread pane and type; X gets `in_reply_to_tweet_id=<root>`.
    - Reply to a post (quoted/reply UI): `msg.ReplyTo` set and no
      ThreadRoot → reply to that post's bare tweet ID.
    - Neither → top-level tweet. **Only valid in X Home**: in a
      breakout room, a bare send has no tweet to attach to, so reject
      with a notice ("breakout rooms mirror one author — reply to a
      post there, or post from X Home"). Breakout thread replies to
      in-room posts still work.
  - Strip the bridge's own `(profile) (link)` last line and parent-quote
    blockquote from the composed body before sending: those are
    rendering decorations for reading, not tweet content. (Plain-text
    body arrives with them; parse-remove by the same helpers that added
    them — strip trailing link line + leading `> ` quote block.)
  - Call `CreateTweet`; on success return the new tweet ID as the
    Matrix message's remote ID so bridgev2 records it and the poller
    dedups it when it later appears in the home timeline (watermark
    already covers it; scoped-ID dedup handles breakouts).
  - `selectMessageSendMode` is irrelevant here — tweets always use the
    REST GraphQL path, never XChat.

- **`HandleMatrixReaction` / `HandleMatrixReactionRemove`** (feed branch):
  - Accept only `❤️` (U+2764 U+FE0F, and bare U+2764). Target tweet =
    `bareTweetID(msg.TargetMessage.ID)`; call Favorite/Unfavorite.
  - Any other emoji → existing read-only-style notice ("only ❤️ likes
    sync to X from feed rooms"), no X call.
  - Caps: `feedCaps.Reaction = CapLevelFullySupported`? No — reactions
    are supported only for ❤️, and bridgev2 has no per-emoji cap. Keep
    `CapLevelRejected`? That hides the reaction UI entirely in Beeper.
    Decision: advertise `CapLevelFullySupported` and enforce ❤️-only in
    the handler with a notice for others. (DM caps already accept any
    emoji and map to X's single kind upstream — check `msgconv`/
    reaction mapping for precedent during implementation.)

- Everything else stays guarded exactly as-is (typing, receipts,
  viewing-chat, edit, deletes, avatar/name/membership/timer/block).

### Caps honesty

`feedCaps.Send` doesn't exist in this bridgev2 version (established in
RevEngine round 1) — no send-feature advertising to change. `Thread`
stays FullySupported. `Reaction` flips Rejected → FullySupported with
the ❤️-only handler enforcement noted above.

### Failure behavior

- CreateTweet/Favorite failure (stale queryId, 429, checkpoint): Matrix
  error with `WithSendNotice(true)` + clear message; poller unaffected.
- Duplicate favorites are idempotent server-side (X returns success on
  re-favorite) — no local dedupe needed.
- A composed reply whose target tweet was deleted: X errors; surface
  the error, don't retry.

## Testing

- Unit: target resolution (thread root vs reply-to vs top-level vs
  breakout-bare-reject) as pure helpers over `database.Message` stubs;
  body decoration stripping; ❤️ normalization (with/without VS16).
- twittermeow: recorded-response fixture parse tests for CreateTweet
  (rest_id extraction) from the Phase 0 probe.
- Falsify against `25d707f` worktree per standing ritual.
- Live smoke (Keith's account, reversible actions only): reply in an
  X Home thread pane → verify on x.com; ❤️ a feed post → verify liked;
  remove ❤️ → verify unliked. Delete test replies via x.com UI after.

## Rollout

1. Phase 0 live probe (queryIds + payloads) — stop-and-report if X
   checkpoints the session.
2. twittermeow ops + fixtures.
3. Connector handlers + caps + tests.
4. Steward gate, push, ship to docker01 (rebuild `sh-twitter`), live
   smoke above.
5. PR body update; RevEngine round on the delta.

## Risks / open questions

- **QueryId rotation**: same exposure as HomeLatestTimeline; config
  override is the mitigation. CreateTweet lag is user-visible (failed
  send with notice), acceptable.
- **Account safety**: posting/liking is normal account activity, but a
  stuck retry loop must never spam. No auto-retry: one attempt per
  Matrix send, fail loud.
- **Author == self**: posts Keith makes from X itself appear in the
  feed as ghost-authored (existing behavior); posts made *from Beeper*
  return their tweet ID and dedup via the normal path.
- Media compose is the natural v2 (upload via `UploadMedia` saga +
  `media_ids` in CreateTweet variables) — out of scope here by design.
