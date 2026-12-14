// Copyright (c) 2026 Keith A. Holloway
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package twittermeow

import "testing"

func TestCheckDoneResponse(t *testing.T) {
	if err := checkDoneResponse("FavoriteTweet", []byte(`{"data":{"favorite_tweet":"Done"}}`)); err != nil {
		t.Fatalf("Done must pass: %v", err)
	}
	if err := checkDoneResponse("UnfavoriteTweet", []byte(`{"data":{"unfavorite_tweet":"Done"}}`)); err != nil {
		t.Fatalf("Done must pass: %v", err)
	}
	if err := checkDoneResponse("FavoriteTweet", []byte(`{"errors":[{"message":"nope"}]}`)); err == nil {
		t.Fatal("graphql error must fail")
	}
	if err := checkDoneResponse("FavoriteTweet", []byte(`{"data":{"favorite_tweet":"Nope"}}`)); err == nil {
		t.Fatal("unexpected value must fail")
	}
	if err := checkDoneResponse("BogusOp", []byte(`{"data":{}}`)); err == nil {
		t.Fatal("unknown op must fail")
	}
}
