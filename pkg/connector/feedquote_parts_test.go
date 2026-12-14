// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package connector

import (
	"testing"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
)

// Regression for the 2026-12-14 azelf delivery: a media-only outer
// post quoting video produced [quoteText(ID=""), mergedVideo(ID="")]
// because convertToMatrix numbered the video "" at index 0 and the
// quote branch prepended a fresh "" part. Bridgev2 sent both
// bubbles but failed to persist the second (UNIQUE constraint on
// bridge_id/room_receiver/id/part_id), so the media part had no DB
// identity for replies/reactions/retries and the
// (profile)(link) line appeared only on the quote bubble above
// the video. Final renumbering must make IDs positional+unique.
func TestRenumberConvertedPartsFixesPrependDuplicates(t *testing.T) {
	parts := []*bridgev2.ConvertedMessagePart{
		{ID: "", Content: &event.MessageEventContent{MsgType: event.MsgText, Body: "quote"}},
		{ID: "", Content: &event.MessageEventContent{MsgType: event.MsgVideo, Body: "caption"}},
		{ID: "2", Content: &event.MessageEventContent{MsgType: event.MsgImage, Body: "extra"}},
	}
	renumberConvertedParts(parts)
	want := []string{"", "1", "2"}
	seen := map[string]bool{}
	for i, part := range parts {
		if string(part.ID) != want[i] {
			t.Fatalf("part %d ID = %q, want %q", i, part.ID, want[i])
		}
		if seen[string(part.ID)] {
			t.Fatalf("duplicate part ID %q", part.ID)
		}
		seen[string(part.ID)] = true
	}
}

func TestRenumberConvertedPartsNilSafe(t *testing.T) {
	renumberConvertedParts(nil)
	parts := []*bridgev2.ConvertedMessagePart{nil, {ID: "9"}}
	renumberConvertedParts(parts)
	if string(parts[1].ID) != "1" {
		t.Fatalf("part after nil = %q, want positional %q", parts[1].ID, "1")
	}
}
