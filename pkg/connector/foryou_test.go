// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package connector

import (
	"strings"
	"testing"

	"maunium.net/go/mautrix/bridgev2/networkid"
)

func TestFeedKindOfPortal(t *testing.T) {
	cases := []struct {
		portalID string
		wantKind string
		wantMir  bool
	}{
		{feedPortalPrefixHome, "home", true},
		{feedPortalPrefixForYou, "foryou", true},
		{feedPortalPrefixAuthor + "42", "author", false},
		{"feed/unknown", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		kind, mir := feedKindOfPortal(c.portalID)
		if kind != c.wantKind || mir != c.wantMir {
			t.Errorf("feedKindOfPortal(%q) = (%q,%v), want (%q,%v)", c.portalID, kind, mir, c.wantKind, c.wantMir)
		}
		// Mirror rooms are a subset of the feed namespace; breakouts are
		// feed portals that are not mirrors.
		if _, isMirror := feedKindOfPortal(c.portalID); c.portalID != "" && !isMirror && !strings.HasPrefix(c.portalID, feedPortalPrefixAuthor) && IsFeedPortalID(networkid.PortalID(c.portalID)) {
			t.Errorf("feedKindOfPortal(%q) missed a feed namespace member", c.portalID)
		}
	}
}

func TestForYouMessageIDScoped(t *testing.T) {
	// For You must not collide with the followers room's bare IDs
	// (bridgev2 dedups by receiver+ID only; the same tweet legitimately
	// appears in both rooms).
	home := feedMessageID(feedPortalPrefixHome, "123")
	foryou := feedMessageID(feedPortalPrefixForYou, "123")
	if home == foryou {
		t.Fatalf("home and foryou message IDs must differ, got %q", home)
	}
	if string(foryou) != "feed/foryou/123" {
		t.Fatalf("foryou ID = %q, want feed/foryou/123", foryou)
	}
	if bareTweetID(string(foryou)) != "123" {
		t.Fatalf("bareTweetID round-trip failed: %q", bareTweetID(string(foryou)))
	}
	// Thread roots in for-you resolve to the scoped copy.
	if got := feedThreadRootID(feedPortalPrefixForYou, "123", ""); got != foryou {
		t.Fatalf("feedThreadRootID = %q, want %q", got, foryou)
	}
}

func TestForYouTopLevelPostAllowed(t *testing.T) {
	if id, ok := feedReplyTarget(feedPortalPrefixForYou, "", ""); !ok || id != "" {
		t.Errorf("foryou bare send = (%q,%v), want top-level allowed", id, ok)
	}
	if id, ok := feedReplyTarget(feedPortalPrefixAuthor+"42", "", ""); ok {
		t.Errorf("breakout bare send must stay rejected, got (%q,%v)", id, ok)
	}
}
