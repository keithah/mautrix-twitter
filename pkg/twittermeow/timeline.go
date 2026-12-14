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
	"net/http"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

// HomeTimelineParams are the variables for the HomeLatestTimeline GraphQL
// operation (X's reverse-chronological "Following" home feed).
type HomeTimelineParams struct {
	Count                  int      `json:"count"`
	IncludePromotedContent bool     `json:"includePromotedContent"`
	LatestControlAvailable bool     `json:"latestControlAvailable"`
	RequestContext         string   `json:"requestContext,omitempty"`
	WithCommunity          bool     `json:"withCommunity"`
	SeenTweetIds           []string `json:"seenTweetIds,omitempty"`
	Cursor                 string   `json:"cursor,omitempty"`
}

// FetchHomeLatestTimelinePage performs one HomeLatestTimeline GraphQL POST
// using the client's logged-in session and returns the raw response body.
// The caller (pkg/feed) owns parsing, filtering and pagination state.
//
// queryID is config-held because X rotates operation ids; callers pass the
// configured value (with a code fallback).
func (c *Client) FetchHomeLatestTimelinePage(ctx context.Context, queryID string, params HomeTimelineParams) ([]byte, error) {
	if params.SeenTweetIds == nil {
		params.SeenTweetIds = []string{}
	}
	if params.RequestContext == "" {
		params.RequestContext = "launch"
	}
	body, err := json.Marshal(map[string]any{
		"variables": params,
		"queryId":   queryID,
		"features":  DefaultGraphQLFeatures(),
	})
	if err != nil {
		return nil, fmt.Errorf("marshal HomeLatestTimeline payload: %w", err)
	}
	url := fmt.Sprintf("https://x.com/i/api/graphql/%s/HomeLatestTimeline", queryID)
	_, respBody, err := c.makeAPIRequest(ctx, apiRequestOpts{
		URL:            url,
		Method:         http.MethodPost,
		Body:           body,
		ContentType:    types.ContentTypeJSON,
		Referer:        "https://x.com/home",
		WithClientUUID: true,
		Idempotent:     true,
	})
	if err != nil {
		return nil, fmt.Errorf("HomeLatestTimeline request: %w", err)
	}
	return respBody, nil
}

// DefaultHomeTimelineQueryID is the built-in fallback operation id for
// the algorithmic HomeTimeline ("For You") operation, verified live
// 2026-12-13. X rotates these; config override wins.
const DefaultHomeTimelineQueryID = "KmJCeZ__ef1fNos7tKN_fg"

// FetchHomeTimelinePage performs one HomeTimeline (For You) GraphQL POST.
// Response envelope matches HomeLatestTimeline
// (data.home.home_timeline_urt.instructions), so pkg/feed parses both.
func (c *Client) FetchHomeTimelinePage(ctx context.Context, queryID string, params HomeTimelineParams) ([]byte, error) {
	if params.SeenTweetIds == nil {
		params.SeenTweetIds = []string{}
	}
	if params.RequestContext == "" {
		params.RequestContext = "launch"
	}
	body, err := json.Marshal(map[string]any{
		"variables": params,
		"queryId":   queryID,
		"features":  DefaultGraphQLFeatures(),
	})
	if err != nil {
		return nil, fmt.Errorf("marshal HomeTimeline payload: %w", err)
	}
	url := fmt.Sprintf("https://x.com/i/api/graphql/%s/HomeTimeline", queryID)
	_, respBody, err := c.makeAPIRequest(ctx, apiRequestOpts{
		URL:            url,
		Method:         http.MethodPost,
		Body:           body,
		ContentType:    types.ContentTypeJSON,
		Referer:        "https://x.com/home",
		WithClientUUID: true,
		Idempotent:     true,
	})
	if err != nil {
		return nil, fmt.Errorf("HomeTimeline request: %w", err)
	}
	return respBody, nil
}

// DefaultGraphQLFeatures returns the feature flags X's web client sends with
// timeline queries. Missing flags default to false server-side, so this is a
// conservative superset matching current twikit/twikit-rs clients.
func DefaultGraphQLFeatures() map[string]bool {
	return map[string]bool{
		"responsive_web_graphql_exclude_directive_enabled":                  true,
		"verified_phone_label_enabled":                                      false,
		"creator_subscriptions_tweet_preview_api_enabled":                   true,
		"responsive_web_graphql_timeline_navigation_enabled":                true,
		"responsive_web_graphql_skip_user_profile_image_extensions_enabled": false,
		"c9s_tweet_anatomy_moderator_badge_enabled":                         true,
		"tweetypie_unmention_optimization_enabled":                          true,
		"responsive_web_edit_tweet_api_enabled":                             true,
		"graphql_is_translatable_rweb_tweet_is_translatable_enabled":        true,
		"view_counts_everywhere_api_enabled":                                true,
		"longform_notetweets_consumption_enabled":                           true,
		"longform_notetweets_rich_text_read_enabled":                        true,
		"longform_notetweets_inline_media_enabled":                          true,
		"rweb_video_timestamps_enabled":                                     true,
		"rweb_video_caption_enable_iframe_link":                             true,
		"rweb_video_caption_enabled":                                        true,
		"responsive_web_media_download_video_enabled":                       true,
		"freedom_of_speech_not_reach_fetch_enabled":                         true,
		"standardized_nudges_misinfo":                                       true,
		"responsive_web_enhance_cards_enabled":                              true,
	}
}

// ProbeGraphQL performs one raw GraphQL mutation POST with the given
// operation name + queryId + variables and returns the response body.
// Used by the write-back Phase 0 probe (and reusable by the eventual
// CreateTweet/FavoriteTweet ops once their queryIds are confirmed).
func (c *Client) ProbeGraphQL(ctx context.Context, operation, queryID string, variables map[string]any) ([]byte, error) {
	body, err := json.Marshal(map[string]any{
		"variables": variables,
		"queryId":   queryID,
		"features":  DefaultGraphQLFeatures(),
	})
	if err != nil {
		return nil, fmt.Errorf("marshal %s payload: %w", operation, err)
	}
	url := fmt.Sprintf("https://x.com/i/api/graphql/%s/%s", queryID, operation)
	_, respBody, err := c.makeAPIRequest(ctx, apiRequestOpts{
		URL:            url,
		Method:         http.MethodPost,
		Body:           body,
		ContentType:    types.ContentTypeJSON,
		Referer:        "https://x.com/home",
		WithClientUUID: true,
		Idempotent:     true,
	})
	if err != nil {
		return nil, fmt.Errorf("%s request: %w", operation, err)
	}
	return respBody, nil
}
