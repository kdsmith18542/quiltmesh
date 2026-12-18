//go:build linux

package hardware

import "testing"

func TestParseNmcliMetered(t *testing.T) {
	cases := []struct {
		out  string
		want bool
	}{
		{"GENERAL.STATE:100 (connected)\nGENERAL.METERED:yes\n", true},
		{"GENERAL.STATE:100 (connected)\nGENERAL.METERED:no\n", false},
		{"GENERAL.STATE:100 (connected)\nGENERAL.METERED:unknown\n", false},
		{"GENERAL.STATE:30 (disconnected)\nGENERAL.METERED:yes\n", false},
		{"GENERAL.STATE:30 (disconnected)\nGENERAL.METERED:yes\nGENERAL.STATE:100 (connected)\nGENERAL.METERED:yes\n", true},
		{"", false},
	}
	for i, c := range cases {
		if got := parseNmcliMetered(c.out); got != c.want {
			t.Errorf("case %d parseNmcliMetered(%q) = %v, want %v", i, c.out, got, c.want)
		}
	}
}
