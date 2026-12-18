package main

import (
	"net/http"
	"testing"
	"time"
)

func TestAllowedHosts(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{"huggingface.co", true},
		{"us.aws.cdn.hf.co", true},
		{"evil.hf.co", true}, // wildcard *.hf.co; Hugging Face controls the zone
		{"hf.co", false},
		{"not-huggingface.co", false},
		{"huggingface.co.evil.example", false},
	}
	for _, c := range cases {
		if got := allowed(c.host); got != c.want {
			t.Errorf("allowed(%q) = %v, want %v", c.host, got, c.want)
		}
	}
}

func TestRetryDelay(t *testing.T) {
	if got := retryDelay("", 5*time.Second); got != 5*time.Second {
		t.Fatalf("empty Retry-After = %v", got)
	}
	if got := retryDelay("7", time.Second); got != 7*time.Second {
		t.Fatalf("seconds Retry-After = %v", got)
	}
	if got := retryDelay("99999", time.Second); got != time.Minute {
		t.Fatalf("huge Retry-After = %v, want capped 1m", got)
	}
	if got := retryDelay("junk", time.Second); got != time.Second {
		t.Fatalf("junk Retry-After = %v", got)
	}
	future := time.Now().Add(10 * time.Second).UTC().Format(http.TimeFormat)
	if got := retryDelay(future, time.Second); got <= 0 || got > 12*time.Second {
		t.Fatalf("date Retry-After = %v", got)
	}
}
