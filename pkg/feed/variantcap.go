// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package feed

import (
	"sort"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

// MaxFeedMediaBytes is the largest media object Beeper/hungryserv
// accepts (~100 MiB advertised, 104.86 MB observed in the upload
// rejection). Feed conversion picks the highest-bitrate video
// variant (DM path's GetHighestBitrateVariant), so a 4K/long video
// blows past this and the upload is rejected — the post then
// arrives as text with a "media too large" notice. Filtering
// variants to under-cap estimates here keeps the DM converter's
// pick legal without touching upstream files.
const MaxFeedMediaBytes = 100 * 1024 * 1024

// variantEstimateBytes estimates a variant's size: bitrate (bit/s)
// is the dominant term; duration comes from VideoInfo.
func variantEstimateBytes(durationMillis, bitrate int) int64 {
	if durationMillis <= 0 || bitrate <= 0 {
		return 0
	}
	return int64(bitrate) * int64(durationMillis) / 8 / 1000
}

// capVideoVariants returns a copy of ai whose video variants are
// capped so the highest-bitrate pick stays under MaxFeedMediaBytes.
// If every variant estimates over the cap (or no variants exist),
// it returns ok=false — the caller drops the attachment instead of
// failing conversion. Zero duration means size is unknowable; the
// attachment is kept unfiltered (prior behavior).
func capVideoVariants(ai *types.AttachmentInfo) (capped *types.AttachmentInfo, ok bool) {
	if ai == nil || len(ai.VideoInfo.Variants) == 0 {
		// No variant list: keep as-is (DM converter falls back to
		// media_url_https). Only a video with variants is capped.
		return ai, true
	}
	dur := ai.VideoInfo.DurationMillis
	if dur <= 0 {
		return ai, true
	}
	keep := make([]types.Variant, 0, len(ai.VideoInfo.Variants))
	for _, v := range ai.VideoInfo.Variants {
		if variantEstimateBytes(dur, v.Bitrate) <= MaxFeedMediaBytes {
			keep = append(keep, v)
		}
	}
	if len(keep) == 0 {
		return nil, false
	}
	sort.Slice(keep, func(i, j int) bool { return keep[i].Bitrate < keep[j].Bitrate })
	cp := *ai
	cp.VideoInfo.Variants = keep
	return &cp, true
}
