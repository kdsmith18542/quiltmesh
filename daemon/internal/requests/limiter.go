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
	maxOpenPerBucketPerDay    = 20
	maxVotesPerBucketPerDay   = 200
	maxReportsPerBucketPerDay = 20
	bucketTTL                 = 24 * time.Hour
	maxBucketStates           = 50000
)

type bucketKey [32]byte

type bucketState struct {
	day      string
	lastSeen time.Time
	creates  int
	votes    int
	reports  int
	voted    map[string]bool
}

// anonymousLimiter keeps short-lived, HMAC-keyed anonymous bucket state in
// memory only. Raw bucket tokens are never stored, logged or persisted, and
// no IP/account identity is involved.
type anonymousLimiter struct {
	mu         sync.Mutex
	secret     []byte
	buckets    map[bucketKey]*bucketState
	now        func() time.Time
	maxCreates int
	maxVotes   int
	maxReports int
	ttl        time.Duration
}

func newLimiter(secret []byte, now func() time.Time) (*anonymousLimiter, error) {
	if len(secret) == 0 {
		secret = make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, err
		}
	} else {
		secret = append([]byte(nil), secret...)
	}
	if now == nil {
		now = time.Now
	}
	return &anonymousLimiter{
		secret:     secret,
		buckets:    map[bucketKey]*bucketState{},
		now:        now,
		maxCreates: maxOpenPerBucketPerDay,
		maxVotes:   maxVotesPerBucketPerDay,
		maxReports: maxReportsPerBucketPerDay,
		ttl:        bucketTTL,
	}, nil
}

func (l *anonymousLimiter) keyFor(raw string) (bucketKey, error) {
	if raw == "" || len(raw) > 128 {
		return bucketKey{}, errors.New("missing or invalid anonymous bucket")
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(b) < 16 || len(b) > 64 {
		return bucketKey{}, errors.New("missing or invalid anonymous bucket")
	}
	mac := hmac.New(sha256.New, l.secret)
	_, _ = mac.Write(b)
	var key bucketKey
	copy(key[:], mac.Sum(nil))
	return key, nil
}

func (l *anonymousLimiter) pruneLocked(now time.Time) {
	if len(l.buckets) < 1024 {
		return
	}
	for k, st := range l.buckets {
		if now.Sub(st.lastSeen) > l.ttl {
			delete(l.buckets, k)
		}
	}
}

func (l *anonymousLimiter) stateLocked(key bucketKey, now time.Time) (*bucketState, bool) {
	now = now.UTC()
	day := now.Format("2006-01-02")
	st, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= maxBucketStates {
			l.pruneLocked(now)
			if len(l.buckets) >= maxBucketStates {
				return nil, false
			}
		}
		st = &bucketState{day: day, lastSeen: now, voted: map[string]bool{}}
		l.buckets[key] = st
	}
	if now.Sub(st.lastSeen) > l.ttl || st.day != day {
		st.day = day
		st.creates = 0
		st.votes = 0
		st.reports = 0
		st.voted = map[string]bool{}
	}
	st.lastSeen = now
	return st, true
}

func (l *anonymousLimiter) allowCreate(key bucketKey, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.stateLocked(key, now)
	if !ok || st.creates >= l.maxCreates {
		return false
	}
	st.creates++
	return true
}

// claimVote returns allowed=false with already=true when this anonymous
// bucket already voted for the request. No voter identity is persisted.
func (l *anonymousLimiter) claimVote(key bucketKey, requestID string, now time.Time) (allowed, already bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.stateLocked(key, now)
	if !ok {
		return false, false
	}
	if st.voted[requestID] {
		return false, true
	}
	if st.votes >= l.maxVotes {
		return false, false
	}
	st.votes++
	st.voted[requestID] = true
	return true, false
}

func (l *anonymousLimiter) releaseVote(key bucketKey, requestID string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.buckets[key]
	if !ok {
		return
	}
	if st.voted[requestID] {
		delete(st.voted, requestID)
		if st.votes > 0 {
			st.votes--
		}
	}
	_ = now
}

func (l *anonymousLimiter) allowReport(key bucketKey, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.stateLocked(key, now)
	if !ok || st.reports >= l.maxReports {
		return false
	}
	st.reports++
	return true
}
