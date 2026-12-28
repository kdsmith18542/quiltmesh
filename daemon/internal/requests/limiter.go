package requests

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"sync"
	"time"
)

const (
	maxOpenPerBucketPerDay    = 10
	maxVotesPerBucketPerDay   = 200
	maxReportsPerBucketPerDay = 20

	// Clients pick their own bucket, so each address has limits too. Those for
	// votes and reports are higher because a household or a mobile network can
	// share one address. New requests are not, so that a few addresses cannot
	// use up maxCreatesPerDay.
	maxOpenPerAddressPerDay          = 10
	maxVotesPerAddressPerDay         = 400
	maxReportsPerAddressPerDay       = 40
	maxVotesPerAddressPerRequestADay = 5

	// maxCreatesPerDay bounds new requests from every address together, so
	// many addresses cannot fill the board in a day. It is global and does
	// not depend on any bucket or address.
	maxCreatesPerDay = 200

	maxLimiterStates = 50000
)

type limiterKey [32]byte

// client is who a write is counted for: its anonymous bucket and its address.
type client struct{ bucket, address limiterKey }

type counts struct {
	lastSeen time.Time
	creates  int
	votes    int
	reports  int
	voted    map[string]int
}

type limits struct{ creates, votes, reports, votesPerRequest int }

// anonymousLimiter counts writes per UTC day, in memory only. Buckets and
// addresses are keyed by an HMAC, never stored, logged or persisted, and
// forgotten when the day ends.
type anonymousLimiter struct {
	mu         sync.Mutex
	secret     []byte
	day        string
	buckets    map[limiterKey]*counts
	addresses  map[limiterKey]*counts
	all        counts // new requests from every client this UTC day
	perBucket  limits
	perAddr    limits
	maxCreates int
	maxStates  int
}

func newLimiter(secret []byte) (*anonymousLimiter, error) {
	if len(secret) == 0 {
		secret = make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, err
		}
	} else {
		secret = append([]byte(nil), secret...)
	}
	return &anonymousLimiter{
		secret:     secret,
		buckets:    map[limiterKey]*counts{},
		addresses:  map[limiterKey]*counts{},
		perBucket:  limits{maxOpenPerBucketPerDay, maxVotesPerBucketPerDay, maxReportsPerBucketPerDay, 1},
		perAddr:    limits{maxOpenPerAddressPerDay, maxVotesPerAddressPerDay, maxReportsPerAddressPerDay, maxVotesPerAddressPerRequestADay},
		maxCreates: maxCreatesPerDay,
		maxStates:  maxLimiterStates,
	}, nil
}

func (l *anonymousLimiter) key(kind string, value []byte) limiterKey {
	mac := hmac.New(sha256.New, l.secret)
	_, _ = mac.Write([]byte(kind))
	_, _ = mac.Write(value)
	return limiterKey(mac.Sum(nil))
}

func (l *anonymousLimiter) clientFor(bucket, address string) (client, error) {
	if bucket == "" || len(bucket) > 128 {
		return client{}, errors.New("missing or invalid anonymous bucket")
	}
	b, err := base64.RawURLEncoding.DecodeString(bucket)
	if err != nil || len(b) < 16 || len(b) > 64 {
		return client{}, errors.New("missing or invalid anonymous bucket")
	}
	return client{bucket: l.key("bucket:", b), address: l.key("address:", []byte(address))}, nil
}

// forgetPastDays drops every count once its day has ended.
func (l *anonymousLimiter) forgetPastDays(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.forgetPastDaysLocked(now)
}

func (l *anonymousLimiter) forgetPastDaysLocked(now time.Time) {
	if day := now.UTC().Format("2006-01-02"); day != l.day {
		l.day = day
		clear(l.buckets)
		clear(l.addresses)
		l.all = counts{}
	}
}

// countsLocked finds or adds the counts for key. A full map gives up its least
// recently seen entry, so that filling it cannot lock out new clients.
func (l *anonymousLimiter) countsLocked(m map[limiterKey]*counts, key limiterKey, now time.Time) *counts {
	c, ok := m[key]
	if !ok {
		if len(m) >= l.maxStates {
			var oldest limiterKey
			var seen time.Time
			for k, v := range m {
				if seen.IsZero() || v.lastSeen.Before(seen) {
					oldest, seen = k, v.lastSeen
				}
			}
			delete(m, oldest)
		}
		c = &counts{voted: map[string]int{}}
		m[key] = c
	}
	c.lastSeen = now
	return c
}

// bothLocked returns the counts of the client's address and bucket. When the
// address is refused, no bucket is added.
func (l *anonymousLimiter) bothLocked(c client, now time.Time, allowed func(*counts, limits) bool) (address, bucket *counts, ok bool) {
	l.forgetPastDaysLocked(now)
	address = l.countsLocked(l.addresses, c.address, now)
	if !allowed(address, l.perAddr) {
		return nil, nil, false
	}
	bucket = l.countsLocked(l.buckets, c.bucket, now)
	return address, bucket, allowed(bucket, l.perBucket)
}

func (l *anonymousLimiter) allowCreate(c client, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.forgetPastDaysLocked(now)
	if l.maxCreates > 0 && l.all.creates >= l.maxCreates {
		return false
	}
	address, bucket, ok := l.bothLocked(c, now, func(n *counts, max limits) bool { return n.creates < max.creates })
	if !ok {
		return false
	}
	l.all.creates++
	address.creates++
	bucket.creates++
	return true
}

// claimVote returns allowed=false with already=true when this anonymous
// bucket already voted for the request. No voter identity is persisted.
func (l *anonymousLimiter) claimVote(c client, requestID string, now time.Time) (allowed, already bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.forgetPastDaysLocked(now)
	if b := l.buckets[c.bucket]; b != nil && b.voted[requestID] > 0 {
		return false, true
	}
	address, bucket, ok := l.bothLocked(c, now, func(n *counts, max limits) bool {
		return n.votes < max.votes && n.voted[requestID] < max.votesPerRequest
	})
	if !ok {
		return false, false
	}
	for _, n := range []*counts{address, bucket} {
		n.votes++
		n.voted[requestID]++
	}
	return true, false
}

// releaseVote takes back a claimed vote that was not saved.
func (l *anonymousLimiter) releaseVote(c client, requestID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, n := range []*counts{l.addresses[c.address], l.buckets[c.bucket]} {
		if n != nil && n.voted[requestID] > 0 {
			n.votes--
			n.voted[requestID]--
		}
	}
}

func (l *anonymousLimiter) allowReport(c client, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	address, bucket, ok := l.bothLocked(c, now, func(n *counts, max limits) bool { return n.reports < max.reports })
	if !ok {
		return false
	}
	address.reports++
	bucket.reports++
	return true
}
