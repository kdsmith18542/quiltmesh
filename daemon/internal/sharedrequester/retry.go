package sharedrequester

import (
	"context"
	"errors"
	mathrand "math/rand/v2"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
)

// How long a request keeps trying a busy donor, and one that no tracker lists,
// which happens for a moment between a donor's sessions.
const (
	retryPause    = 200 * time.Millisecond
	retryMaxPause = 500 * time.Millisecond
	noRouteWindow = 1500 * time.Millisecond
	busyWindow    = 15 * time.Second
)

// retryNotStarted runs try until it succeeds, fails after the donor was sent
// input, or has waited long enough. Only discovery finds a donor's next
// session, so a request with fixed routes is tried once.
func retryNotStarted[T any](ctx context.Context, s *Service, discovers bool, try func() (*T, error)) (*T, error) {
	start := time.Now()
	var busy error
	for pause := retryPause; ; pause = min(2*pause, retryMaxPause) {
		resp, err := try()
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		switch {
		case !discovers:
			return nil, err
		case errors.Is(err, sharednode.ErrNotStarted):
			busy = err
		case !errors.Is(err, ErrNoRoute):
			return nil, err
		}
		window := noRouteWindow
		if busy != nil {
			window, err = busyWindow, busy
		}
		if time.Since(start)+pause > window {
			return nil, err
		}
		// Uneven pauses keep waiting requesters from trying all at once.
		if err := s.pause(ctx, pause/2+mathrand.N(pause/2)); err != nil {
			return nil, err
		}
	}
}
