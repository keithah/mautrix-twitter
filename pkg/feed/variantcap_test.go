// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package feed

import (
	"testing"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

func TestCapVideoVariants(t *testing.T) {
	mk := func(durMillis int, bitrates ...int) *types.AttachmentInfo {
		ai := &types.AttachmentInfo{}
		ai.VideoInfo.DurationMillis = durMillis
		for _, br := range bitrates {
			ai.VideoInfo.Variants = append(ai.VideoInfo.Variants, types.Variant{Bitrate: br, ContentType: "video/mp4"})
		}
		return ai
	}
	// 60s: 8 Mbps ≈ 60 MB kept, 20 Mbps ≈ 150 MB dropped.
	got, ok := capVideoVariants(mk(60000, 8000000, 20000000))
	if !ok || len(got.VideoInfo.Variants) != 1 || got.VideoInfo.Variants[0].Bitrate != 8000000 {
		t.Errorf("cap = %+v ok=%v, want only 8000000", got, ok)
	}
	// All over: ok=false.
	if _, ok := capVideoVariants(mk(60000, 15000000)); ok {
		t.Error("all over cap: ok=true, want false")
	}
	// Zero duration: kept unfiltered.
	got, ok = capVideoVariants(mk(0, 20000000))
	if !ok || len(got.VideoInfo.Variants) != 1 {
		t.Errorf("zero duration: ok=%v variants=%d, want kept", ok, len(got.VideoInfo.Variants))
	}
	// No variants: kept (DM converter falls back to media URL).
	got, ok = capVideoVariants(mk(60000))
	if !ok || got == nil {
		t.Errorf("no variants: ok=%v, want true", ok)
	}
	if variantEstimateBytes(60000, 8000000) > MaxFeedMediaBytes {
		t.Error("estimate for 60s@8Mbps should be under cap")
	}
	if variantEstimateBytes(60000, 15000000) <= MaxFeedMediaBytes {
		t.Error("estimate for 60s@15Mbps should exceed cap")
	}
}
