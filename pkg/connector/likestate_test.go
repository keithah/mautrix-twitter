// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package connector

import "testing"

// Keith's report: hearted in Beeper (synced to X), removed on x.com,
// but the heart stayed in Beeper. Inbound reconciliation is the fix.
func TestFeedLikeDelta(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name     string
		liked    *bool
		hasRe    bool
		wantAdd  bool
		wantRemo bool
	}{
		{"unknown state does nothing", nil, false, false, false},
		{"unknown state with reaction does nothing", nil, true, false, false},
		{"liked on X, no heart here -> add", &yes, false, true, false},
		{"liked on X, heart here -> no-op", &yes, true, false, false},
		{"unliked on X, heart here -> remove", &no, true, false, true},
		{"unliked on X, no heart -> no-op", &no, false, false, false},
	}
	for _, c := range cases {
		add, remove := feedLikeDelta(c.liked, c.hasRe)
		if add != c.wantAdd || remove != c.wantRemo {
			t.Errorf("%s: feedLikeDelta = (add=%v, remove=%v), want (add=%v, remove=%v)",
				c.name, add, remove, c.wantAdd, c.wantRemo)
		}
	}
}
