// S2 spike: HTTPS range fetching from the upstream host. Throwaway code.
//
//	qm-https whole  -url <resolve-url> -out file            # plain single-stream download
//	qm-https ranges -url <resolve-url> -manifest m.json -out file -par 4
//
// Resolves once (no redirect following), checks the redirect target host
// against the allowlist (SPEC §5 step 6), then talks to the signed CDN URL
// directly. Every tile is verified against its BLAKE3 id; the whole file
// against the upstream SHA-256 (x-linked-etag).
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lukechampine.com/blake3"
)

// Hosts allowed to serve bytes. Suffix match on the redirect target.
var allow = []string{"huggingface.co", ".hf.co"}

func allowed(host string) bool {
	host = strings.ToLower(host)
	for _, a := range allow {
		if strings.HasPrefix(a, ".") {
			if strings.HasSuffix(host, a) && len(host) > len(a) {
				return true
			}
		} else if host == a {
			return true
		}
	}
	return false
}

// retryDelay returns the server's Retry-After (seconds or HTTP date),
// bounded to one minute, or fallback if absent/unparseable.
func retryDelay(v string, fallback time.Duration) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return fallback
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		d := time.Duration(n) * time.Second
		if d > time.Minute {
			return time.Minute
		}
		return d
	}
	if t, err := http.ParseTime(v); err == nil {
		d := time.Until(t)
		if d < 0 {
			return 0
		}
		if d > time.Minute {
			return time.Minute
		}
		return d
	}
	return fallback
}

type resolved struct {
	cdn       string
	sha256    string
	size      int64
	rateLimit string
	expires   time.Time
	chain     []string
}

var extraAllow = new(string)

var client = &http.Client{
	Timeout:       0,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport:     &http.Transport{MaxIdleConnsPerHost: 64, ForceAttemptHTTP2: true},
}

func resolve(u string) (*resolved, error) {
	r := &resolved{}
	cur := u
	for hop := 0; hop < 5; hop++ {
		pu, err := url.Parse(cur)
		if err != nil {
			return nil, err
		}
		lab := *extraAllow != "" && pu.Host == *extraAllow // lab only: tunnel to the mirror
		if !lab && (pu.Scheme != "https" || !allowed(pu.Hostname())) {
			return nil, fmt.Errorf("host %q not on the allowlist", pu.Host)
		}
		r.chain = append(r.chain, pu.Hostname())
		req, _ := http.NewRequest("HEAD", cur, nil)
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		resp.Body.Close()
		if e := resp.Header.Get("X-Linked-Etag"); e != "" {
			r.sha256 = strings.Trim(e, `"`)
			fmt.Sscan(resp.Header.Get("X-Linked-Size"), &r.size)
		}
		if rl := resp.Header.Get("RateLimit"); rl != "" {
			r.rateLimit = rl
		}
		switch {
		case resp.StatusCode >= 300 && resp.StatusCode < 400:
			loc, err := pu.Parse(resp.Header.Get("Location"))
			if err != nil {
				return nil, err
			}
			cur = loc.String()
			if exp := loc.Query().Get("Expires"); exp != "" {
				var s int64
				fmt.Sscan(exp, &s)
				r.expires = time.Unix(s, 0)
			}
		case resp.StatusCode == 200:
			if resp.Header.Get("Accept-Ranges") != "bytes" {
				return nil, errors.New("final host does not accept ranges")
			}
			r.cdn = cur
			if r.size == 0 {
				r.size = resp.ContentLength
			}
			return r, nil
		default:
			return nil, fmt.Errorf("HEAD %s: %s", pu.Host, resp.Status)
		}
	}
	return nil, errors.New("too many redirects")
}

type stats struct {
	Mode         string      `json:"mode"`
	Par          int         `json:"par,omitempty"`
	Bytes        int64       `json:"bytes"`
	Seconds      float64     `json:"seconds"`
	MbitPerS     float64     `json:"mbit_per_s"`
	Chain        []string    `json:"redirect_hosts"`
	RateLimit    string      `json:"ratelimit_after_resolve"`
	URLValidFor  string      `json:"signed_url_valid_for"`
	Status       map[int]int `json:"status_counts"`
	Retries      int64       `json:"retries"`
	TilesBad     int64       `json:"tiles_failed_verification"`
	SlowestTileS float64     `json:"slowest_tile_s"`
	SHA256OK     bool        `json:"sha256_ok"`
}

func main() {
	if len(os.Args) < 2 {
		fmt.Println("usage: qm-https whole|ranges ...")
		os.Exit(2)
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	fs.StringVar(extraAllow, "lab-allow", "", "also accept this host:port over plain http (lab tunnels only)")
	u := fs.String("url", "", "pinned resolve URL")
	out := fs.String("out", "", "output file")
	man := fs.String("manifest", "", "tile manifest (ranges mode)")
	par := fs.Int("par", 4, "parallel ranges")
	st := fs.String("stats", "", "write stats JSON here")
	fs.Parse(os.Args[2:])
	r, err := resolve(*u)
	if err != nil {
		fmt.Fprintln(os.Stderr, "resolve:", err)
		os.Exit(1)
	}
	s := &stats{Mode: os.Args[1], Chain: r.chain, RateLimit: r.rateLimit, Status: map[int]int{}}
	if !r.expires.IsZero() {
		s.URLValidFor = time.Until(r.expires).Round(time.Minute).String()
	}
	t0 := time.Now()
	switch os.Args[1] {
	case "whole":
		err = whole(r, *out, s)
	case "ranges":
		s.Par = *par
		err = ranges(r, *u, *man, *out, *par, s)
	}
	s.Seconds = time.Since(t0).Seconds()
	s.MbitPerS = float64(s.Bytes) * 8 / s.Seconds / 1e6
	if err == nil {
		sum, e := fileSHA(*out)
		err = e
		s.SHA256OK = sum == r.sha256
	}
	j, _ := json.MarshalIndent(s, "", "  ")
	fmt.Println(string(j))
	if *st != "" {
		os.WriteFile(*st, j, 0o644)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func whole(r *resolved, out string, s *stats) error {
	resp, err := client.Get(r.cdn)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	s.Status[resp.StatusCode]++
	if resp.StatusCode != 200 {
		return fmt.Errorf("GET: %s", resp.Status)
	}
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer f.Close()
	n, err := io.CopyBuffer(f, resp.Body, make([]byte, 4<<20))
	s.Bytes = n
	return err
}

type manifest struct {
	Tiles []struct {
		ID     string `json:"id"`
		Offset int64  `json:"offset"`
		Length int64  `json:"length"`
	} `json:"tiles"`
}

func ranges(r *resolved, resolveURL, manPath, out string, par int, s *stats) error {
	var m manifest
	b, err := os.ReadFile(manPath)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Truncate(r.size); err != nil {
		return err
	}
	var (
		mu       sync.Mutex
		next     int
		bytes    atomic.Int64
		retries  atomic.Int64
		bad      atomic.Int64
		slowest  float64
		cdn      = r.cdn
		firstErr error
		wg       sync.WaitGroup
	)
	getCDN := func() string { mu.Lock(); defer mu.Unlock(); return cdn }
	reresolve := func() {
		if nr, err := resolve(resolveURL); err == nil {
			mu.Lock()
			cdn = nr.cdn
			mu.Unlock()
		}
	}
	for w := 0; w < par; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 0, 1<<20)
			for {
				mu.Lock()
				i := next
				next++
				mu.Unlock()
				if i >= len(m.Tiles) {
					return
				}
				t := m.Tiles[i]
				ok := false
				for attempt := 0; attempt < 5 && !ok; attempt++ {
					if attempt > 0 {
						retries.Add(1)
						time.Sleep(time.Duration(attempt) * time.Second)
					}
					tt := time.Now()
					req, _ := http.NewRequest("GET", getCDN(), nil)
					req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", t.Offset, t.Offset+t.Length-1))
					resp, err := client.Do(req)
					if err != nil {
						continue
					}
					mu.Lock()
					s.Status[resp.StatusCode]++
					mu.Unlock()
					if resp.StatusCode == 403 {
						resp.Body.Close()
						reresolve() // signed URL expired
						continue
					}
					if resp.StatusCode == 429 {
						wait := retryDelay(resp.Header.Get("Retry-After"), 5*time.Second)
						resp.Body.Close()
						time.Sleep(wait)
						continue
					}
					if resp.StatusCode != 206 {
						resp.Body.Close()
						continue
					}
					buf = buf[:0]
					h := blake3.New(32, nil)
					data, err := io.ReadAll(io.TeeReader(io.LimitReader(resp.Body, t.Length+1), h))
					resp.Body.Close()
					if err != nil || t.Length < 0 || int64(len(data)) != t.Length {
						continue
					}
					if "tile:"+hex.EncodeToString(h.Sum(nil)) != t.ID {
						bad.Add(1)
						continue
					}
					if _, err := f.WriteAt(data, t.Offset); err != nil {
						continue
					}
					bytes.Add(t.Length)
					d := time.Since(tt).Seconds()
					mu.Lock()
					if d > slowest {
						slowest = d
					}
					mu.Unlock()
					ok = true
				}
				if !ok {
					mu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("tile %d failed 5 times", i)
					}
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	s.Bytes, s.Retries, s.TilesBad, s.SlowestTileS = bytes.Load(), retries.Load(), bad.Load(), slowest
	return firstErr
}

func fileSHA(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, make([]byte, 4<<20)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
