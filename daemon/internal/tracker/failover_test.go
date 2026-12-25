package tracker

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestFailoverAsksAFailedTrackerLast(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := Failover{now: func() time.Time { return now }}
	urls := []string{" https://a/", "", "https://b", "https://a"}
	order := func(want ...string) {
		t.Helper()
		if got := f.Order(urls); !slices.Equal(got, want) {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
	ask := func(ctx context.Context, err error) {
		_ = f.Ask(ctx, "https://a", nil, func(context.Context, *Client) error { return err })
	}
	order("https://a", "https://b")
	ask(context.Background(), errors.New("down"))
	order("https://b", "https://a")
	now = now.Add(downFor)
	order("https://a", "https://b")
	ask(context.Background(), errors.New("down"))
	ask(context.Background(), nil)
	order("https://a", "https://b")
	// A requester that gave up says nothing about the tracker.
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	ask(gone, context.Canceled)
	order("https://a", "https://b")
}

func TestFailoverGivesUpOnASilentTracker(t *testing.T) {
	var f Failover
	start := time.Now()
	err := f.Ask(context.Background(), "https://a", nil, func(ctx context.Context, _ *Client) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if err == nil || time.Since(start) > askTimeout+time.Second || !f.Down("https://a/") {
		t.Fatalf("err = %v after %v, down = %v", err, time.Since(start), f.Down("https://a/"))
	}
}
