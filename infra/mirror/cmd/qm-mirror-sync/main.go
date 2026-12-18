// qm-mirror-sync copies one pinned upstream file into the mirror directory.
//
//	qm-mirror-sync -repo Qwen/Qwen3-8B-GGUF -commit <40-hex> -file Qwen3-8B-Q4_K_M.gguf \
//	               -dir /srv/quiltmesh/models -budget-gb 1000
//
// Only https on the allowlist (huggingface.co, *.hf.co) is followed. The
// file is streamed to a temp name, its SHA-256 is checked against the
// upstream X-Linked-Etag, and only then renamed to <sha256>. It refuses to
// start if the directory would go over its size budget.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var allow = []string{"huggingface.co", ".hf.co"}

func allowed(h string) bool {
	h = strings.ToLower(h)
	for _, a := range allow {
		if strings.HasPrefix(a, ".") {
			if strings.HasSuffix(h, a) && len(h) > len(a) {
				return true
			}
		} else if h == a {
			return true
		}
	}
	return false
}

func die(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...); os.Exit(1) }

func dirSize(d string) (int64, error) {
	var n int64
	err := filepath.WalkDir(d, func(_ string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			return nil
		}
		i, err := e.Info()
		if err != nil {
			return err
		}
		n += i.Size()
		return nil
	})
	return n, err
}

func main() {
	repo := flag.String("repo", "", "owner/name")
	commit := flag.String("commit", "", "pinned 40-hex commit")
	file := flag.String("file", "", "file name in the repo")
	dir := flag.String("dir", "/srv/quiltmesh/models", "mirror directory")
	budget := flag.Float64("budget-gb", 1000, "size budget for the directory, GB")
	flag.Parse()
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(*commit) || *repo == "" || *file == "" ||
		strings.ContainsAny(*file, "/\\") {
		die("need -repo, a 40-hex -commit and a plain -file name")
	}
	cl := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			ResponseHeaderTimeout: 30 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		},
	}
	cur := fmt.Sprintf("https://huggingface.co/%s/resolve/%s/%s", *repo, *commit, url.PathEscape(*file))
	var sha string
	var size int64
	var resp *http.Response
	for hop := 0; ; hop++ {
		u, err := url.Parse(cur)
		if err != nil || u.Scheme != "https" || !allowed(u.Hostname()) || hop > 5 {
			die("refusing %q (not https on the allowlist, or too many redirects)", cur)
		}
		resp, err = cl.Get(cur)
		if err != nil {
			die("get: %v", err)
		}
		if e := resp.Header.Get("X-Linked-Etag"); e != "" {
			sha = strings.Trim(e, `"`)
			fmt.Sscan(resp.Header.Get("X-Linked-Size"), &size)
		}
		if resp.StatusCode/100 == 3 {
			loc, err := u.Parse(resp.Header.Get("Location"))
			resp.Body.Close()
			if err != nil {
				die("bad redirect")
			}
			cur = loc.String()
			continue
		}
		break
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		die("upstream: %s", resp.Status)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(sha) {
		die("upstream gave no SHA-256 (X-Linked-Etag)")
	}
	dst := filepath.Join(*dir, sha)
	if _, err := os.Stat(dst); err == nil {
		fmt.Printf("already mirrored: %s\n", sha)
		return
	}
	used, err := dirSize(*dir)
	if err != nil {
		die("size check: %v", err)
	}
	if float64(used+size) > *budget*1e9 {
		die("over budget: %.1f GB used + %.1f GB > %.0f GB", float64(used)/1e9, float64(size)/1e9, *budget)
	}
	tmp, err := os.CreateTemp(*dir, ".partial-*")
	if err != nil {
		die("temp: %v", err)
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	t0 := time.Now()
	n, err := io.CopyBuffer(io.MultiWriter(tmp, h), resp.Body, make([]byte, 4<<20))
	if err != nil {
		die("download: %v", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sha || n != size {
		die("verification failed: got %s (%d bytes), upstream says %s (%d bytes)", got, n, sha, size)
	}
	if err := tmp.Sync(); err != nil {
		die("sync: %v", err)
	}
	if err := tmp.Close(); err != nil {
		die("close: %v", err)
	}
	if err := os.Chmod(tmp.Name(), 0o444); err != nil {
		die("chmod: %v", err)
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		die("rename: %v", err)
	}
	fmt.Printf("mirrored %s/%s@%s -> %s (%.2f GB, %.0f Mbit/s, SHA-256 verified)\n",
		*repo, *file, (*commit)[:8], sha, float64(n)/1e9, float64(n)*8/time.Since(t0).Seconds()/1e6)
}
