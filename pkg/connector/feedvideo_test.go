// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package connector

import (
	"testing"

	"go.mau.fi/mautrix-twitter/pkg/feed"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

// Feed posts must not hand the DM converter a video whose
// highest-bitrate variant exceeds the homeserver upload cap:
// conversion then fails ("media too large") and the post arrives
// text-only with an error notice. mediaAttachments (feed layer)
// caps variants before conversion; oversize-everywhere videos are
// dropped so the post still delivers as text.
func TestFeedVideoVariantCappedEndToEnd(t *testing.T) {
	mk := func(bitrates ...int) *feed.Post {
		ai := &types.AttachmentInfo{Type: "video", IDStr: "vid1"}
		ai.VideoInfo.DurationMillis = 60000
		for _, br := range bitrates {
			ai.VideoInfo.Variants = append(ai.VideoInfo.Variants, types.Variant{
				Bitrate: br, ContentType: "video/mp4", URL: "https://video.twimg.com/x.mp4",
			})
		}
		return &feed.Post{ID: "1", Media: []*types.AttachmentInfo{ai}}
	}
	// Highest variant 20 Mbps * 60s ≈ 150 MB: must step down so the
	// DM converter's highest pick is the 8 Mbps (≈60 MB) variant.
	md := mk(256000, 1000000, 2176000, 8000000, 20000000).ToMessageData()
	if len(md.Attachments) != 1 || md.Attachments[0].Video == nil {
		t.Fatalf("attachments = %+v, want 1 video", md.Attachments)
	}
	hi, err := md.Attachments[0].Video.VideoInfo.GetHighestBitrateVariant()
	if err != nil {
		t.Fatal(err)
	}
	if hi.Bitrate != 8000000 {
		t.Errorf("highest bitrate after cap = %d, want 8000000", hi.Bitrate)
	}
	// Every variant over cap: attachment dropped, post still converts.
	md = mk(15000000, 20000000).ToMessageData()
	if len(md.Attachments) != 0 {
		t.Errorf("all-oversize: attachments = %d, want 0 (dropped)", len(md.Attachments))
	}
}
