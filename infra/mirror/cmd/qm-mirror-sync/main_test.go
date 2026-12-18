package main

import "testing"

func TestAllowedHosts(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{"huggingface.co", true},
		{"HUGGINGFACE.CO", true},
		{"us.aws.cdn.hf.co", true},
		{"evil.hf.co", true},
		{"hf.co", false},
		{"hf.co.evil.example", false},
		{"not-huggingface.co", false},
		{"huggingface.co.evil.example", false},
	}
	for _, c := range cases {
		if got := allowed(c.host); got != c.want {
			t.Errorf("allowed(%q) = %v, want %v", c.host, got, c.want)
		}
	}
}
