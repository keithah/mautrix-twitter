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

func videoAI(durMillis int, bitrates ...int) *types.AttachmentInfo {
	ai := &types.AttachmentInfo{}
	ai.VideoInfo.DurationMillis = durMillis
	for _, br := range bitrates {
		ai.VideoInfo.Variants = append(ai.VideoInfo.Variants, types.Variant{
			Bitrate: br, ContentType: "video/mp4", URL: "https://video.twimg.com/v.mp4",
		})
	}
	return ai
}

func TestHighestFitVariant(t *testing.T) {
	// 60s: 8 Mbps ≈ 60 MB fits, 20 Mbps ≈ 150 MB doesn't → pick 8 Mbps.
	best, ok := highestFitVariant(videoAI(60000, 256000, 1000000, 8000000, 20000000))
	if !ok || best.Bitrate != 8000000 {
		t.Errorf("best=%d ok=%v, want 8000000,true", best.Bitrate, ok)
	}
	// All over cap (15 Mbps*60s ≈ 112 MB): no fit.
	if _, ok := highestFitVariant(videoAI(60000, 15000000, 20000000)); ok {
		t.Error("all over: ok=true, want false")
	}
	// Zero duration: fall back to highest (prior behavior).
	best, ok = highestFitVariant(videoAI(0, 1000000, 8000000))
	if !ok || best.Bitrate != 8000000 {
		t.Errorf("zero dur: best=%d ok=%v, want 8000000,true", best.Bitrate, ok)
	}
	// No variants: false.
	if _, ok := highestFitVariant(videoAI(60000)); ok {
		t.Error("no variants: ok=true, want false")
	}
}

func TestCollectOverflow(t *testing.T) {
	// Fits: no overflow.
	if link := collectOverflow(videoAI(60000, 8000000)); link != nil {
		t.Errorf("fits: link=%+v, want nil", link)
	}
	// Oversize best: direct link + size string mentioning MB.
	link := collectOverflow(videoAI(60000, 20000000))
	if link == nil || link.URL == "" || link.Size == "" {
		t.Fatalf("oversize: link=%+v, want url+size", link)
	}
	if link.Size != "143.1 MB" {
		t.Errorf("size = %q, want 143.1 MB (20Mbps*60s)", link.Size)
	}
}

func TestMediaAttachmentsOverflowLinks(t *testing.T) {
	p := &Post{ID: "1", Media: []*types.AttachmentInfo{
		{Type: "video", VideoInfo: types.VideoInfo{DurationMillis: 60000, Variants: []types.Variant{{Bitrate: 20000000, ContentType: "video/mp4", URL: "https://video.twimg.com/big.mp4"}}}},
	}}
	atts := mediaAttachments(p)
	if len(atts) != 0 {
		t.Errorf("attachments = %d, want 0 (oversize dropped, never downgraded)", len(atts))
	}
	if len(p.OverflowLinks) != 1 || p.OverflowLinks[0].URL != "https://video.twimg.com/big.mp4" {
		t.Errorf("overflow = %+v, want 1 direct link", p.OverflowLinks)
	}
}

func TestMediaAttachmentsFitsKeepsBestOnly(t *testing.T) {
	ai := videoAI(60000, 256000, 1000000, 8000000, 20000000)
	ai.Type = "video"
	p := &Post{ID: "1", Media: []*types.AttachmentInfo{ai}}
	atts := mediaAttachments(p)
	if len(atts) != 1 || atts[0].Video == nil {
		t.Fatalf("atts = %+v, want 1 video", atts)
	}
	if len(atts[0].Video.VideoInfo.Variants) != 1 {
		t.Fatalf("variants = %d, want exactly the best-fit single variant", len(atts[0].Video.VideoInfo.Variants))
	}
	if atts[0].Video.VideoInfo.Variants[0].Bitrate != 8000000 {
		t.Errorf("bitrate = %d, want 8000000", atts[0].Video.VideoInfo.Variants[0].Bitrate)
	}
	if len(p.OverflowLinks) != 0 {
		t.Errorf("overflow = %+v, want none when mirrored", p.OverflowLinks)
	}
}
