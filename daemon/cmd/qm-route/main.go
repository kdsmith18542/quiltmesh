// qm-route builds and re-plans metadata-only warm-route hints for Shared mode
// requests from signed manifest metadata and donor availability hints (09 §3).
// It can read explicit route JSON and/or discover signed hints from configured
// trackers; it never contacts donors or relays and never emits or reads prompt
// content.
//
//	qm-route plan -request request.json -routes routes.json [-out plan.json]
//	qm-route plan -request request.json -tracker URL [-out plan.json]
//	qm-route replan -request request.json -routes routes.json \
//	  [-previous plan.json] [-failed-stage stage] [-failed-donor ed25519:...]
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

const version = "0.1.0"

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "qm-route:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: qm-route <plan|replan|version> [flags]")
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(stdout, "qm-route", version)
		return nil
	case "plan":
		return runPlan(args[1:], stdout, stderr, false)
	case "replan":
		return runPlan(args[1:], stdout, stderr, true)
	default:
		return errors.New("usage: qm-route <plan|replan|version> [flags]")
	}
}

func decodeStrictFile(path string, dst any) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("file path is required")
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > 4<<20 {
		return errors.New("input must be a regular file under 4 MiB")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errors.New("invalid JSON")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("trailing data after JSON")
	}
	return nil
}

func discoverRoutes(req warmroute.PlanRequest, trackerURLs []string, now time.Time) ([]warmroute.RouteEntry, error) {
	out := make([]warmroute.RouteEntry, 0, 8)
	seen := map[string]bool{}
	responded := false
	var lastErr error
	for _, raw := range trackerURLs {
		base := strings.TrimSpace(raw)
		if base == "" {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		resp, err := tracker.NewClient(base, nil).Routes(ctx, req.Manifest, "")
		cancel()
		if err != nil {
			lastErr = err
			continue
		}
		responded = true
		for _, ann := range resp.Routes {
			if len(out) >= 256 {
				break
			}
			if err := tracker.VerifyRouteAnnounce(ann, now); err != nil {
				continue
			}
			if ann.Hint.Manifest != req.Manifest {
				continue
			}
			entry := ann.Hint.WarmRouteEntry()
			key := strings.Join([]string{entry.Stage, entry.DonorID, entry.SessionID, entry.RelayURL, entry.RelayTicket}, "\x00")
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, entry)
		}
	}
	if !responded && len(out) == 0 {
		if lastErr != nil {
			return nil, fmt.Errorf("tracker unavailable: %v", lastErr)
		}
		return nil, errors.New("no tracker responded")
	}
	return out, nil
}

func runPlan(args []string, stdout, stderr io.Writer, replan bool) error {
	name := "plan"
	if replan {
		name = "replan"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	requestPath := fs.String("request", "", "warm-route plan request JSON")
	routesPath := fs.String("routes", "", "optional route availability hints JSON array (or use -tracker discovery)")
	outPath := fs.String("out", "", "optional output plan JSON path (0600)")
	previousPath := fs.String("previous", "", "previous plan JSON for replan stage-to-donor mapping")
	var trackerURLs []string
	fs.Func("tracker", "tracker base URL for signed metadata-only warm-route hint discovery (repeatable)", func(v string) error {
		if v = strings.TrimSpace(v); v != "" {
			trackerURLs = append(trackerURLs, v)
		}
		return nil
	})
	var failedStages, failedDonors []string
	if replan {
		fs.Func("failed-stage", "stage that failed and should be re-planned (repeatable)", func(v string) error {
			if strings.TrimSpace(v) == "" {
				return errors.New("empty stage")
			}
			failedStages = append(failedStages, strings.TrimSpace(v))
			return nil
		})
		fs.Func("failed-donor", "donor node id to exclude globally (repeatable)", func(v string) error {
			if strings.TrimSpace(v) == "" {
				return errors.New("empty donor id")
			}
			failedDonors = append(failedDonors, strings.TrimSpace(v))
			return nil
		})
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("usage: qm-route %s [flags]", name)
	}
	if strings.TrimSpace(*requestPath) == "" || (strings.TrimSpace(*routesPath) == "" && len(trackerURLs) == 0) {
		return fmt.Errorf("%s: -request and at least one of -routes/-tracker are required", name)
	}
	var req warmroute.PlanRequest
	if err := decodeStrictFile(*requestPath, &req); err != nil {
		return fmt.Errorf("request: %w", err)
	}
	now := time.Now().UTC()
	var routes []warmroute.RouteEntry
	if strings.TrimSpace(*routesPath) != "" {
		if err := decodeStrictFile(*routesPath, &routes); err != nil {
			return fmt.Errorf("routes: %w", err)
		}
	}
	if len(trackerURLs) > 0 {
		discovered, err := discoverRoutes(req, trackerURLs, now)
		if err != nil {
			return fmt.Errorf("route discovery: %w", err)
		}
		routes = append(routes, discovered...)
	}
	var plan warmroute.Plan
	var err error
	if replan {
		var prev *warmroute.Plan
		if strings.TrimSpace(*previousPath) != "" {
			var loaded warmroute.Plan
			if err := decodeStrictFile(*previousPath, &loaded); err != nil {
				return fmt.Errorf("previous plan: %w", err)
			}
			prev = &loaded
		}
		plan, err = warmroute.Replan(prev, req, routes, failedStages, failedDonors, now)
	} else {
		plan, err = warmroute.Build(req, routes, now)
	}
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if strings.TrimSpace(*outPath) != "" {
		if dir := filepath.Dir(*outPath); dir != "." && dir != string(filepath.Separator) {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
		}
		if err := os.WriteFile(*outPath, raw, 0o600); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "wrote %s\n", *outPath)
		return nil
	}
	_, err = stdout.Write(raw)
	return err
}
