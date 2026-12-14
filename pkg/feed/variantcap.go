// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package feed

import (
	"fmt"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

// MaxFeedMediaBytes is the largest media object Beeper/hungryserv
// accepts (~100 MiB advertised, 104.86 MB observed in the upload
// rejection). The DM converter picks the highest-bitrate video
// variant (GetHighestBitrateVariant), so a long/4K video blows past
// this and the upload is rejected — the post then arrives as text
// with a "media too large" notice.
//
// Policy (Keith, 2026-12-14: no downgraded quality): mirror the
// highest-quality variant that fits under the cap. When even the
// best variant is oversize, do NOT step down to a worse copy —
// drop the inline upload and let the connector surface the
// direct video URL + size + reason in the post text (original
// quality stays one click away at video.twimg.com).
const MaxFeedMediaBytes = 100 * 1024 * 1024

// variantEstimateBytes estimates a variant's size: bitrate (bit/s)
// is the dominant term; duration comes from VideoInfo.
func variantEstimateBytes(durationMillis, bitrate int) int64 {
	if durationMillis <= 0 || bitrate <= 0 {
		return 0
	}
	return int64(bitrate) * int64(durationMillis) / 8 / 1000
}

// highestFitVariant returns the highest-bitrate variant whose
// estimated size fits under MaxFeedMediaBytes. ok=false when every
// variant is oversize (or there are none). Zero duration (unknown
// size) falls back to the overall highest bitrate, prior behavior.
func highestFitVariant(ai *types.AttachmentInfo) (best types.Variant, ok bool) {
	if ai == nil || len(ai.VideoInfo.Variants) == 0 {
		return types.Variant{}, false
	}
	dur := ai.VideoInfo.DurationMillis
	var highest types.Variant
	for _, v := range ai.VideoInfo.Variants {
		if v.Bitrate > highest.Bitrate {
			highest = v
		}
	}
	if dur <= 0 {
		return highest, true
	}
	bestFit := types.Variant{}
	found := false
	for _, v := range ai.VideoInfo.Variants {
		if variantEstimateBytes(dur, v.Bitrate) <= MaxFeedMediaBytes && (!found || v.Bitrate > bestFit.Bitrate) {
			bestFit, found = v, true
		}
	}
	return bestFit, found
}

// videoOverflowLink returns (url, sizeStr, oversize) for the direct
// video link to surface when the best variant doesn't fit.
// sizeStr is the estimated size of the highest-bitrate variant,
// human-formatted. ok=false when there is no variant URL at all.
func videoOverflowLink(ai *types.AttachmentInfo) (url string, sizeStr string, ok bool) {
	if ai == nil || len(ai.VideoInfo.Variants) == 0 {
		return "", "", false
	}
	highest := ai.VideoInfo.Variants[0]
	for _, v := range ai.VideoInfo.Variants[1:] {
		if v.Bitrate > highest.Bitrate {
			highest = v
		}
	}
	size := variantEstimateBytes(ai.VideoInfo.DurationMillis, highest.Bitrate)
	return highest.URL, humanBytes(size), true
}

func humanBytes(n int64) string {
	if n <= 0 {
		return "unknown size"
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KB", "MB", "GB", "TB"}
	v := float64(n)
	u := -1
	for v >= unit && u < len(units)-1 {
		v /= unit
		u++
	}
	return fmt.Sprintf("%.1f %s", v, units[u])
}

// OverflowLink is a direct video URL for an attachment that did not
// fit the mirror cap. Size is the estimated size of the original
// (highest-bitrate) variant.
type OverflowLink struct {
	URL  string
	Size string
}

// collectOverflow returns the overflow link for ai when its best
// variant doesn't fit, else nil.
func collectOverflow(ai *types.AttachmentInfo) *OverflowLink {
	if _, ok := highestFitVariant(ai); ok {
		return nil
	}
	url, size, ok := videoOverflowLink(ai)
	if !ok || url == "" {
		return nil
	}
	return &OverflowLink{URL: url, Size: size}
}
