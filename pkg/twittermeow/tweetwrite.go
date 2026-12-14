// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package twittermeow

import (
	"context"
	"encoding/json"
	"fmt"
)

// Write-back tweet operations (feed rooms). QueryIds were verified
// live in the Phase 0 probe (2026-12-13, login 5483482): stale
// twikit-era values 404, these returned "Done" / a created tweet.
// X rotates operation ids — config overrides are the mitigation
// (feed.create_tweet_query_id etc. in the connector config).

const (
	DefaultCreateTweetQueryID     = "wR5Z_lEibLvkew3tF9w-Sg"
	DefaultFavoriteTweetQueryID   = "lI07N6Otwv1PhnEgXILM7A"
	DefaultUnfavoriteTweetQueryID = "ZYKSe-w7KEslx3JhSIk5LA"
	DefaultDeleteTweetQueryID     = "nxpZCY2K-I6QoFHAHeojFQ"
)

// CreateTweet posts a top-level tweet (replyToID=="") or a reply to
// the given tweet. Returns the new tweet's rest_id.
func (c *Client) CreateTweet(ctx context.Context, queryID, text, replyToID string) (string, error) {
	if queryID == "" {
		queryID = DefaultCreateTweetQueryID
	}
	variables := map[string]any{
		"tweet_text":   text,
		"dark_request": false,
		"media": map[string]any{
			"media_entities":     []any{},
			"possibly_sensitive": false,
		},
		"semantic_annotation_ids": []string{},
	}
	if replyToID != "" {
		variables["reply"] = map[string]any{
			"in_reply_to_tweet_id":   replyToID,
			"exclude_reply_user_ids": []string{},
		}
	}
	body, err := c.ProbeGraphQL(ctx, "CreateTweet", queryID, variables)
	if err != nil {
		return "", err
	}
	var resp struct {
		Data struct {
			CreateTweet struct {
				TweetResults struct {
					Result struct {
						RestID string `json:"rest_id"`
					} `json:"result"`
				} `json:"tweet_results"`
			} `json:"create_tweet"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("CreateTweet: decode response: %w", err)
	}
	if len(resp.Errors) > 0 {
		return "", fmt.Errorf("CreateTweet: %s", resp.Errors[0].Message)
	}
	id := resp.Data.CreateTweet.TweetResults.Result.RestID
	if id == "" {
		return "", fmt.Errorf("CreateTweet: no rest_id in response: %.200s", body)
	}
	return id, nil
}

// FavoriteTweet likes a tweet. Idempotent server-side.
func (c *Client) FavoriteTweet(ctx context.Context, queryID, tweetID string) error {
	if queryID == "" {
		queryID = DefaultFavoriteTweetQueryID
	}
	body, err := c.ProbeGraphQL(ctx, "FavoriteTweet", queryID, map[string]any{"tweet_id": tweetID})
	if err != nil {
		return err
	}
	return checkDoneResponse("FavoriteTweet", body)
}

// UnfavoriteTweet removes a like. Idempotent server-side.
func (c *Client) UnfavoriteTweet(ctx context.Context, queryID, tweetID string) error {
	if queryID == "" {
		queryID = DefaultUnfavoriteTweetQueryID
	}
	body, err := c.ProbeGraphQL(ctx, "UnfavoriteTweet", queryID, map[string]any{"tweet_id": tweetID})
	if err != nil {
		return err
	}
	return checkDoneResponse("UnfavoriteTweet", body)
}

// DeleteTweet deletes one of the account's own tweets.
func (c *Client) DeleteTweet(ctx context.Context, queryID, tweetID string) error {
	if queryID == "" {
		queryID = DefaultDeleteTweetQueryID
	}
	body, err := c.ProbeGraphQL(ctx, "DeleteTweet", queryID, map[string]any{
		"tweet_id":     tweetID,
		"dark_request": false,
	})
	if err != nil {
		return err
	}
	var resp struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	_ = json.Unmarshal(body, &resp)
	if len(resp.Errors) > 0 {
		return fmt.Errorf("DeleteTweet: %s", resp.Errors[0].Message)
	}
	return nil
}

func checkDoneResponse(op string, body []byte) error {
	var resp struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("%s: decode response: %w", op, err)
	}
	if len(resp.Errors) > 0 {
		return fmt.Errorf("%s: %s", op, resp.Errors[0].Message)
	}
	key := map[string]string{
		"FavoriteTweet":   "favorite_tweet",
		"UnfavoriteTweet": "unfavorite_tweet",
	}[op]
	if raw, ok := resp.Data[key]; ok && string(raw) == `"Done"` {
		return nil
	}
	return fmt.Errorf("%s: unexpected response: %.200s", op, body)
}
