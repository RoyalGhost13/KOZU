package main

import (
	"encoding/json"
	"testing"
)

type testMatch struct {
	Segment     string      `json:"segment"`
	Translation string      `json:"translation"`
	Quality     json.Number `json:"quality"`
}

func toAnon(in []testMatch) []struct {
	Segment     string      `json:"segment"`
	Translation string      `json:"translation"`
	Quality     json.Number `json:"quality"`
} {
	out := make([]struct {
		Segment     string      `json:"segment"`
		Translation string      `json:"translation"`
		Quality     json.Number `json:"quality"`
	}, len(in))
	for i, m := range in {
		out[i].Segment, out[i].Translation, out[i].Quality = m.Segment, m.Translation, m.Quality
	}
	return out
}

func TestPickCleanMatch(t *testing.T) {
	clean := []testMatch{{Translation: "Bună dimineața", Quality: "74"}}
	cases := []struct {
		name    string
		top     string
		matches []testMatch
		want    string
	}{
		{"clean top untouched, no matches", "Bună dimineața", nil, "Bună dimineața"},
		{"clean top wins over matches", "Bună dimineața", clean, "Bună dimineața"},
		{"trailing question mark is fine", "Ce faci aici?", nil, "Ce faci aici?"},
		{"mid-word ? skipped for clean match",
			"diminea?a", append(clean, testMatch{Translation: "x?y", Quality: "90"}), "Bună dimineața"},
		{"space-hyphen-letter skipped",
			"Vino -ncoace", []testMatch{{Translation: "Vino încoace", Quality: "50"}}, "Vino încoace"},
		{"legit hyphens untouched", "mi-ai spus", nil, "mi-ai spus"},
		{"all garbled falls back to top", "a?b", []testMatch{{Translation: "c?d", Quality: "80"}}, "a?b"},
		{"empty top with clean match", "", clean, "Bună dimineața"},
		{"distinct marker skipped in matches",
			"a?b", []testMatch{{Translation: "PLEASE SELECT TWO DISTINCT LANGUAGES", Quality: "99"}}, "a?b"},
	}
	for _, c := range cases {
		if got := pickCleanMatch(c.top, toAnon(c.matches)); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}
