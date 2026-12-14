// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package feed

import (
	"testing"

	"github.com/tidwall/gjson"
)

// legacy.favorited is the authenticated viewer's own like state; a
// live probe confirmed it flips to true after liking and back after
// unliking (1 true / 148 false while liked). A missing flag must stay
// nil so no reconciliation is attempted.
func TestParseViewerLiked(t *testing.T) {
	cases := []struct {
		name    string
		legacy  string
		wantNil bool
		want    bool
	}{
		{"favorited true", `{"id_str":"1","full_text":"x","favorited":true}`, false, true},
		{"favorited false", `{"id_str":"2","full_text":"x","favorited":false}`, false, false},
		{"flag absent", `{"id_str":"3","full_text":"x"}`, true, false},
	}
	for _, c := range cases {
		raw := `{"__typename":"Tweet","rest_id":"1","legacy":` + c.legacy + `}`
		post := parseTweetResult(gjson.Parse(raw))
		if post == nil {
			t.Fatalf("%s: post did not parse", c.name)
		}
		if c.wantNil {
			if post.ViewerLiked != nil {
				t.Errorf("%s: ViewerLiked = %v, want nil", c.name, *post.ViewerLiked)
			}
			continue
		}
		if post.ViewerLiked == nil {
			t.Fatalf("%s: ViewerLiked = nil, want %v", c.name, c.want)
		}
		if *post.ViewerLiked != c.want {
			t.Errorf("%s: ViewerLiked = %v, want %v", c.name, *post.ViewerLiked, c.want)
		}
	}
}
