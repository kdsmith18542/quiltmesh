// qm-plan runs the baseline Phase 1 compiler cost model and emits a tile
// priority plan file (usable with qm-daemon -tile-plan) plus a summary.
//
//	qm-plan -model-id qwen3-8b-q4km -context 4096 -out plan.json
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/compiler"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
)

const version = "0.1.0"

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "qm-plan:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("qm-plan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	modelID := fs.String("model-id", "", "catalogue entry id or manifest model id (default: choose best fitting)")
	contextTokens := fs.Int("context", 4096, "context tokens to plan for")
	maxLoss := fs.Float64("max-quality-loss-pct", 10, "hard quality-loss ceiling in percentage points")
	bandwidthMbps := fs.Float64("bandwidth-mbps", 50, "assumed download bandwidth Mbit/s")
	profilePath := fs.String("profile-json", "", "optional hardware profile JSON (default: detect locally)")
	outPath := fs.String("out", "", "write the plan JSON for qm-daemon -tile-plan (empty = summary only)")
	var neededTiles, neededRoles stringList
	fs.Var(&neededTiles, "needed-tile", "tile id the session/plan needs next (repeatable)")
	fs.Var(&neededRoles, "needed-role", "tile role the session/plan needs next (repeatable)")
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		fmt.Fprintln(stdout, "qm-plan", version)
		return nil
	}
	if fs.NArg() != 0 {
		return errors.New("usage: qm-plan [flags]")
	}
	entries, err := catalog.Load()
	if err != nil {
		return err
	}
	var profile hardware.Profile
	if strings.TrimSpace(*profilePath) != "" {
		raw, err := os.ReadFile(*profilePath)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &profile); err != nil {
			return fmt.Errorf("profile JSON: %w", err)
		}
	} else {
		profile = hardware.Detect(".")
	}
	p, err := compiler.Compile(profile, entries, compiler.Request{
		ModelID:           *modelID,
		ContextTokens:     *contextTokens,
		MaxQualityLossPct: *maxLoss,
		BandwidthMbps:     *bandwidthMbps,
		NeededTiles:       neededTiles,
		NeededRoles:       neededRoles,
	})
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, p.Summary())
	if *outPath != "" {
		raw, err := json.MarshalIndent(p.TilePlan, "", "  ")
		if err != nil {
			return err
		}
		raw = append(raw, '\n')
		if dir := filepath.Dir(*outPath); dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		if err := os.WriteFile(*outPath, raw, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "wrote %s\n", *outPath)
	}
	return nil
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return errors.New("empty value")
	}
	*s = append(*s, v)
	return nil
}
