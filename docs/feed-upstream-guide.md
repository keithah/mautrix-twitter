# Keeping the feed feature rebaseable

## What this branch is

`feat/x-home-feed` adds two X home-timeline mirrors ("feed - followers"
chronological room + "feed - for you" algorithmic room + per-author
breakout rooms) to the `sh-twitter` fork, plus write-back (posts,
thread replies, ❤️ likes) and inbound like-state sync.

Fork rules (don't break these):

- `main` on this fork stays a **clean upstream mirror** — never commit
  feature work to it. Monthly upstream fast-forwards land there directly.
- All feature work lives on `feat/x-home-feed` (PR #1) and rebases onto
  `origin/main` as needed.
- New feature code goes in **new files**. Existing upstream files only get
  small, single-purpose guards/hooks. If a change needs a bigger edit to an
  upstream file, extract a helper in a feed file and call it from one line.

## File map

New files (zero rebase conflict expected — they don't exist upstream):

| File | Role |
|---|---|
| `pkg/feed/feed.go`, `parse.go`, `parse_test.go`, `quoted_test.go` | parser/mapper/filter core |
| `pkg/feed/likestate_test.go`, `feed_findings_r*.go` | regression tests |
| `pkg/connector/feedpoll.go` | poller, catch-up, commands |
| `pkg/connector/feedportal.go` | portal keys, ChatInfo, conversion, backfill fetch |
| `pkg/connector/feedstate.go` | retry sets + breakout checkpoint state machine |
| `pkg/connector/feedwrite.go` | posts / thread replies / ❤️ likes handlers |
| `pkg/connector/feed_*_test.go` / `likestate_test.go` / `forwarded_by_test.go` | connector tests |
| `pkg/twittermeow/timeline.go` | `HomeLatestTimeline` + `HomeTimeline` (For You) fetches + `ProbeGraphQL` |
| `pkg/twittermeow/tweetwrite.go` | `CreateTweet` / `FavoriteTweet` / `UnfavoriteTweet` / `DeleteTweet` |
| `Dockerfile.local` | fork deployment image |

Upstream files touched (small hunks only — rebase conflicts land here):

| File | What | Keep it tiny |
|---|---|---|
| `pkg/connector/config.go` | `FeedConfig` struct + split-path upgrader copies | 3 sites; never dotted `"feed.enabled"` strings |
| `pkg/connector/example-config.yaml` | `feed:` example block | key set must match the struct |
| `pkg/connector/dbmeta.go` | `Feed` field on `PortalMetadata`, `FeedPortalMetadata` type | the checkpoint machinery lives in `feedstate.go` — don't grow this file again |
| `pkg/connector/client.go` | poller fields, start/stop in connect/disconnect | — |
| `pkg/connector/connector.go` | command registration | 1 line |
| `pkg/connector/handlematrix.go` | feed guards at the top of each handler | one guard block per handler, no logic inline |
| `pkg/connector/capabilities.go` | `feedCaps` | dedicated clone, nothing upstream changed |
| `pkg/connector/chatinfo.go` | `GetChatInfo` feed branch | 1 guard |
| `pkg/connector/backfill.go` | `FetchMessages` feed override key | 1 branch |
| `pkg/connector/ids.go` | nil-client guard in `MakeEventSender` | 1 guard |

## Monthly rebase checklist

1. `git fetch origin upstream`
2. `git rebase origin/main upstream/main` — or, on this fork,
   `git rebase origin/main` (this fork's `main` is itself an upstream FF)
3. Resolve conflicts file-by-file using the map above. Behavior to preserve:
   - feed rooms reject everything except text sends and ❤️ reactions;
   - the poll watermark only advances on successful delivery and never
     regresses (see `feedstate.go` / `feedpoll.go`);
   - backfill persists cursor/watermark only in `CompleteCallback`.
4. `GOEXPERIMENT=jsonv2 go vet ./pkg/... && go test ./pkg/... -count=1`
5. Ship: tar the tree (exclude `._*`), rebuild `sh-twitter` on docker01,
   confirm the binary contains the new handlers (`strings`), watch one
   poll cycle.

## Config keys that must survive upgrades

All `feed.*` keys need **three** registrations or the upgrader drops them:

1. struct field in `pkg/connector/config.go` (`FeedConfig`),
2. `helper.Copy(up.X, "feed", "<key>")` — split segments, never one dotted
   string (a dotted copy silently misses and the upgrader resets the key),
3. matching entry in `pkg/connector/example-config.yaml`.

Prove survival by grepping the live config for key+value after a restart.

## X queryId rotation

X rotates GraphQL operation ids (`HomeLatestTimeline`, `HomeTimeline`,
`CreateTweet`, `FavoriteTweet`, `UnfavoriteTweet`, `DeleteTweet`).
Built-in defaults live in `pkg/twittermeow/timeline.go` /
`tweetwrite.go`; overrides belong in the live config `feed:` block
(`home_latest_timeline_query_id`, `home_timeline_query_id`,
`create_tweet_query_id`, `favorite_tweet_query_id`,
`unfavorite_tweet_query_id`). For fresh ids, harvest from the community
twitter-openapi placeholder and verify with **one reversible live pair**
(favorite→unfavorite, create→delete) before putting an id in code.
