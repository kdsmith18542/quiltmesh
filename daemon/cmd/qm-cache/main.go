// qm-cache is an explicit operator/user CLI for the donor-managed verified
// cache: add verified files, list/stats, enforce limits and remove entries.
// It only touches <state-dir>/cache and never user local model files.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/cache"
)

func defaultStateDir() string {
	if v := strings.TrimSpace(os.Getenv("QUILTMESH_STATE_DIR")); v != "" {
		return v
	}
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		dir = "."
	}
	return filepath.Join(dir, "quiltmesh")
}

func openCache(stateDir string, maxBytes uint64, maxFreePct int) (*cache.Manager, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, errors.New("state-dir is required")
	}
	if maxBytes == 0 {
		maxBytes = cache.DefaultMaxBytes
	}
	return cache.Open(cache.Config{
		Root: filepath.Join(stateDir, "cache"), MaxBytes: maxBytes, MaxFreePct: maxFreePct,
	})
}

func printJSON(w io.Writer, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(raw))
	return err
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "qm-cache:", err)
		os.Exit(1)
	}
}

func addCommon(fs *flag.FlagSet) (stateDir *string, maxBytes *uint64, maxFreePct *int) {
	fs.SetOutput(io.Discard)
	stateDir = fs.String("state-dir", defaultStateDir(), "daemon state directory")
	maxBytes = fs.Uint64("max-bytes", cache.DefaultMaxBytes, "donor cache quota bytes")
	maxFreePct = fs.Int("max-free-pct", cache.DefaultMaxFree, "minimum free filesystem percentage")
	return
}

func run(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: qm-cache <add|list|stats|remove|enforce> [flags]")
	}
	switch args[0] {
	case "add":
		return runAdd(args[1:], stdout)
	case "list":
		return runList(args[1:], stdout)
	case "stats":
		return runStats(args[1:], stdout)
	case "remove":
		return runRemove(args[1:], stdout)
	case "enforce":
		return runEnforce(args[1:], stdout)
	case "prune":
		return runPrune(args[1:], stdout)
	default:
		return errors.New("usage: qm-cache <add|list|stats|remove|enforce|prune> [flags]")
	}
}

func runAdd(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	stateDir, maxBytes, maxFreePct := addCommon(fs)
	id := fs.String("id", "", "cache entry id")
	manifestRef := fs.String("manifest", "", "optional man:/tile: digest")
	var specs []string
	fs.Func("file", "verified source file name=path (repeatable)", func(v string) error {
		if strings.TrimSpace(v) != "" {
			specs = append(specs, v)
		}
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *id == "" || len(specs) == 0 {
		return errors.New("add: -id and at least one -file name=path are required")
	}
	mgr, err := openCache(*stateDir, *maxBytes, *maxFreePct)
	if err != nil {
		return err
	}
	sources := make([]cache.SourceFile, 0, len(specs))
	for _, spec := range specs {
		name, path, ok := strings.Cut(spec, "=")
		if !ok || name == "" || path == "" {
			return errors.New("add: -file must be name=path")
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("add: source must be a regular file")
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		h := sha256.New()
		if _, err := io.Copy(h, io.LimitReader(f, info.Size()+1)); err != nil {
			f.Close()
			return err
		}
		f.Close()
		sources = append(sources, cache.SourceFile{
			Name: name, Path: path, SHA256: hex.EncodeToString(h.Sum(nil)),
		})
	}
	entry, evicted, err := mgr.AddEntry(*id, strings.TrimSpace(*manifestRef), sources)
	if err != nil {
		return err
	}
	return printJSON(stdout, map[string]any{"entry": entry, "evicted": evicted, "stats": mgr.Stats()})
}

func runList(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	stateDir, maxBytes, maxFreePct := addCommon(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	mgr, err := openCache(*stateDir, *maxBytes, *maxFreePct)
	if err != nil {
		return err
	}
	entries := mgr.List()
	if entries == nil {
		entries = []cache.Entry{}
	}
	return printJSON(stdout, map[string]any{"entries": entries, "stats": mgr.Stats()})
}

func runStats(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	stateDir, maxBytes, maxFreePct := addCommon(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	mgr, err := openCache(*stateDir, *maxBytes, *maxFreePct)
	if err != nil {
		return err
	}
	return printJSON(stdout, mgr.Stats())
}

func runRemove(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("remove", flag.ContinueOnError)
	stateDir, maxBytes, maxFreePct := addCommon(fs)
	id := fs.String("id", "", "cache entry id")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *id == "" {
		return errors.New("remove: -id is required")
	}
	mgr, err := openCache(*stateDir, *maxBytes, *maxFreePct)
	if err != nil {
		return err
	}
	removed, err := mgr.Remove(*id)
	if err != nil {
		return err
	}
	return printJSON(stdout, map[string]any{"removed": removed, "stats": mgr.Stats()})
}

func runEnforce(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("enforce", flag.ContinueOnError)
	stateDir, maxBytes, maxFreePct := addCommon(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	mgr, err := openCache(*stateDir, *maxBytes, *maxFreePct)
	if err != nil {
		return err
	}
	if err := mgr.SetLimits(*maxBytes, *maxFreePct); err != nil {
		return err
	}
	evicted, err := mgr.Enforce()
	if err != nil {
		return err
	}
	if evicted == nil {
		evicted = []cache.Entry{}
	}
	return printJSON(stdout, map[string]any{"evicted": evicted, "stats": mgr.Stats()})
}

func runPrune(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("prune", flag.ContinueOnError)
	stateDir, maxBytes, maxFreePct := addCommon(fs)
	maxAge := fs.Duration("max-age", 720*time.Hour, "remove cache entries not used within this duration")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *maxAge <= 0 {
		return errors.New("prune: -max-age must be positive")
	}
	mgr, err := openCache(*stateDir, *maxBytes, *maxFreePct)
	if err != nil {
		return err
	}
	evicted, err := mgr.PruneOlderThan(*maxAge)
	if err != nil {
		return err
	}
	if evicted == nil {
		evicted = []cache.Entry{}
	}
	return printJSON(stdout, map[string]any{"evicted": evicted, "stats": mgr.Stats()})
}
