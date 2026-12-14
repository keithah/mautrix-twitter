# X feed rendering v2: reply context, threads (header line removed 2026-12-13)

Date: 2026-12-12 · Status: approved by Keith (mock `sketches/feed-ui/index-v2.html`)
Branch: `feat/x-home-feed` in `keithah/mautrix-twitter` · Builds on `3da85e2`

## Goal

Make bridged X posts read like posts, not chat fragments:

1. ~~Every message starts with a header line~~ — removed 2026-12-13 (Beeper shows sender + timestamp above each bubble; in-body header duplicated them). No `(Twitter)` suffix in feed message bodies.
2. Every reply shows the post it replies to:
   - parent present in this room → the reply is threaded under it (click opens Beeper's thread pane with the replies we already delivered);
   - parent absent (other author, filtered, breakout) → the parent post is quoted inline at the top of the reply (author, text, link). Threading is gated on the root resolving in-room (stored or same batch) — a lone reply threads under its parent's ultimate root when that resolves, else reply relation + this inline quote. (Amended 2026-12-13: the brief unconditional-threading experiment fabricated phantom roots and suppressed this fallback; see rendering-change 3 below.);
   - parent payload unavailable → `Replying to @handle` + link fallback.
3. Quote-tweets keep the shipped blockquote; reposts keep `Forwarded by`; media rendering unchanged. All three decorations compose (parent → text → quote → (profile)/(link) → Forwarded-by).

Explicitly out: comments-on-demand fetches (TweetDetail), profile peeks, engagement counts, link previews. Clicking a person does nothing beyond the profile links (Matrix has no person-page action); ghosts remain lazy sender identities.

## Data already available (no new X endpoints)

- `Post.Author` (`types.User`: Name, ScreenName), `AuthorID`, `CreatedAt`, `Permalink` — parsed today.
- `Post.ReplyToID` + `IsReply` — parsed today.
- Parent post payload: for bundled replies the root is in the same page (`TimelineTimelineModule`, `ConversationID`); for lone replies X does **not** embed the parent body — only `in_reply_to_status_id_str`. Parent-quote rendering therefore uses, in order:
  1. the bundled/root post when present in the same page/batch (also the threaded case);
  2. a previously delivered post in this room (stored message content — author/text resolvable via bridgev2 DB lookup by bare/scoped ID);
  3. fallback text line `Replying to @screen_name` using the reply's own author-record hints when present, else just the `(link)`-style pointer (profile URL of the parent unknown without a fetch → use `https://x.com/i/status/<id>`).
- `relationship_perspectives.following`, quoted post (`Post.Quoted`), media — unchanged.

Note honestly in the PR: case (2)'s stored-content lookup needs author+text from the DB message row (sender + body); if the stored body lacks the parent's author handle we still render name-or-ID + text + link. No extra timeline fetches are introduced.

## Rendering changes (`pkg/connector/feedportal.go`, `convertFeedPostInBatch`)

Per message, on the first text part (quoted-media parts detached/re-appended as today):

1. ~~**Header line first**~~ — **removed 2026-12-13 per Keith**: Beeper already shows sender name/handle + timestamp above every bubble; the in-body `Name @handle · time` line only duplicated them. Messages open with the post text (parent quote above it when unresolved); `(profile) (link)` last line remains.

   - Name resolution: `Author.Name` → `@ScreenName` → AuthorID (same chain as `quotedAuthorName`/`reposterDisplayName`; factor one helper `feedAuthorLabel(post) (name, handle)`).
   - For reposts the header shows the ORIGINAL author (sender identity today); the reposter remains in the `Forwarded by` line.
   - Media-only posts: header still rendered (text part may be the media caption part).
2. **Parent quote before the text** when the reply is not threaded-in-room: prepend blockquote (Body: `> @handle: text` lines + `Replying to ... (link)`; HTML: same blockquote style as quotes, with `(link)` anchor to parent permalink). Parent permalink via `feed.PermalinkFor(parentHandleOrI, parentID)`.
3. **Threading** (amended 2026-12-13 after live evidence): set `converted.ThreadRoot` unconditionally on the decision — bridgev2 fabricates a deterministic MXID for an unstored root and Beeper renders dangling-root threads; the stored-or-in-batch resolvability gate left fresh module replies flat. Module root is derived from the items' `in_reply_to` links (the post nothing replies to), NOT the entryId suffix, which live payloads show carrying the newest post's ID. Existing unthreaded rows are not repaired (bridgev2 drops duplicate deliveries). The existing reply relation (`converted.ReplyTo`) stays for non-threaded replies.
4. **Suffix removal**: feed ghost display names drop the `(Twitter)` template. Implementation: feed portals' `GetUserInfo` path uses `wrapUserInfo` with `FormatDisplayname` (`{{ .DisplayName }} (Twitter)` default in `example-config.yaml`). Feed-specific: when wrapping for feed senders, format as `Name (@handle)` without the suffix. Scope carefully — DM ghosts keep current naming (out of scope, avoids changing hosted-parity DMs). The robust place is a feed-ghost flag: `MakeEventSender` ghosts are shared with DMs, so instead change only the feed room's *message* header (item 1) and leave ghost profile names alone? Decision needed in implementation review: changing ghost names feed-wide also renames the same ghost in DMs (same MXID). Keith's screenshot complaint is about the feed room roster/sender labels. Safest correct scope: header line (item 1) satisfies "if it says it in the username" for feed messages; do **not** rename ghosts globally. Record explicitly.
5. `(profile) (link)` and `Forwarded by` appends unchanged, after the quote blocks.

## Parser changes (`pkg/feed`)

- Expose parent resolution inputs: ensure `Post.ReplyToID`, `ConversationID`, `InThreadModule` are set for lone replies too (`ConversationID` already from `conversation_id_str`; verify lone-reply root == parent semantics in tests).
- Add `Post.ParentHint` (screen name) only if present in payload (`reply_to_user_results` where X provides it in newer shapes) — optional, no wire change required for v2; keep minimal: no new parsing beyond what's tested against fixtures.

## Tests (RED first, falsified vs `3da85e2`)

- Pure helpers: `feedAuthorLabel` (name/handle/ID fallbacks), header formatting (Body + HTML), parent-quote block formatting (present/absent/fallback), thread-root decision extension.
- Parser: lone reply carries ReplyToID + ConversationID.
- Existing suites stay green; new tests fail on pre-fix head.

## Verification

- `go vet` + `go test ./pkg/feed/ ./pkg/connector/ ./pkg/twittermeow/`
- Falsification worktree vs `3da85e2`
- Steward gate at new head; CodeRabbit round 12 still rate-limited (missing pass recorded) — retry when allowance refills
- Live smoke (Keith): scroll X Home — no in-body header line, a lone reply with parent quote, a threaded reply opening in thread pane, no `(Twitter)` in feed message bodies

## Non-goals

Posting/liking, fetching comments/profiles on demand, renaming DM ghosts, engagement counts, link previews.
