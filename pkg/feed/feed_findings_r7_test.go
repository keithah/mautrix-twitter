// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Regression tests for CodeRabbit round-7 findings (feed package):
// blocked keywords must match HTML-escaped post text as displayed,
// while the stored raw Text stays byte-identical for conversion.

package feed

import "testing"

func TestFilterBlockedKeywordMatchesHTMLEscapedText(t *testing.T) {
	posts := []*Post{{ID: "100", Text: "fish &amp; chips"}}
	v := &Variables{BlockedKeywords: []string{"fish & chips"}}
	if got := v.Filter(posts); len(got) != 0 {
		t.Fatalf("decoded keyword must block escaped text, got %d posts", len(got))
	}
	// Raw stored text is unchanged by filtering.
	if posts[0].Text != "fish &amp; chips" {
		t.Fatalf("stored text mutated: %q", posts[0].Text)
	}
	// Angle brackets behave the same way.
	posts2 := []*Post{{ID: "101", Text: "a &lt;b&gt; c"}}
	v2 := &Variables{BlockedKeywords: []string{"<b>"}}
	if got := v2.Filter(posts2); len(got) != 0 {
		t.Fatalf("decoded keyword must block escaped angle brackets, got %d", len(got))
	}
	// A literal "&lt;" in the displayed text must not be double-decoded
	// into "<": the escaped form "&amp;lt;" displays as "&lt;".
	posts3 := []*Post{{ID: "102", Text: "literal &amp;lt; here"}}
	v3 := &Variables{BlockedKeywords: []string{"&lt;"}}
	if got := v3.Filter(posts3); len(got) != 0 {
		t.Fatalf("displayed &lt; must match keyword &lt;, got %d", len(got))
	}
	v4 := &Variables{BlockedKeywords: []string{"<"}}
	if got := v4.Filter(posts3); len(got) != 1 {
		t.Fatalf("displayed &lt; must not match keyword < after single decode, got %d posts", len(got))
	}
}
