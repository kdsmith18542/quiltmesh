package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/attest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relayconfig"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transparency"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/update"
)

func runRelease(args []string) error {
	fs := flag.NewFlagSet("release", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var keyPaths []string
	fs.Func("key", "hybrid signer private key file (repeatable; 2-or-3 threshold keys)", func(v string) error {
		if v != "" {
			keyPaths = append(keyPaths, v)
		}
		return nil
	})
	in := fs.String("in", "", "release payload JSON file")
	out := fs.String("out", "", "output release DSSE envelope file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(keyPaths) == 0 || *in == "" || *out == "" {
		return errors.New("release: at least one -key plus -in and -out are required")
	}
	var rel update.Release
	if err := decodeStrictFile(*in, &rel); err != nil {
		return fmt.Errorf("parse release: %w", err)
	}
	signers := make([]*provenance.Signer, 0, len(keyPaths))
	for _, path := range keyPaths {
		s, err := loadSigner(path)
		if err != nil {
			return err
		}
		signers = append(signers, s)
	}
	env, err := update.SignRelease(signers, &rel)
	if err != nil {
		return err
	}
	return writeEnvelope(*out, env)
}

func runVerifyUpdate(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("verify-update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	in := fs.String("in", "", "release DSSE envelope file")
	keysPath := fs.String("keys", "", "pinned update-keys JSON file")
	at := fs.String("at", "", "optional RFC3339 verification time (default now)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *in == "" || *keysPath == "" {
		return errors.New("verify-update: -in and -keys are required")
	}
	pinned, err := update.LoadKeysFile(*keysPath)
	if err != nil {
		return fmt.Errorf("update keys: %w", err)
	}
	env, err := readEnvelopeFile(*in)
	if err != nil {
		return err
	}
	now := time.Now()
	if *at != "" {
		parsed, err := time.Parse(time.RFC3339, *at)
		if err != nil {
			return errors.New("verify-update: invalid -at time")
		}
		now = parsed
	}
	vr, err := update.VerifyRelease(env, pinned, now)
	if err != nil {
		return err
	}
	out, err := json.MarshalIndent(map[string]any{
		"sequence":        vr.Release.Sequence,
		"version":         vr.Release.Version,
		"channel":         vr.Release.Channel,
		"emergency":       vr.Release.Emergency,
		"signed_by_count": len(vr.SignedBy),
		"payload_digest":  vr.PayloadDigest,
		"sbom_hash":       vr.Release.SBOMHash,
	}, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(out))
	return err
}

func runDenylist(args []string) error {
	fs := flag.NewFlagSet("denylist", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	keyPath := fs.String("key", "", "auditor hybrid key file (0600)")
	in := fs.String("in", "", "denylist record JSON payload")
	out := fs.String("out", "", "output signed CBOR denylist record")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *keyPath == "" || *in == "" || *out == "" {
		return errors.New("denylist: -key, -in and -out are required")
	}
	signer, err := loadSigner(*keyPath)
	if err != nil {
		return err
	}
	var rec audit.DenyRecord
	if err := decodeStrictFile(*in, &rec); err != nil {
		return fmt.Errorf("parse denylist record: %w", err)
	}
	raw, err := audit.SignDenyRecord(rec, signer.Ed25519)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		return err
	}
	return os.WriteFile(*out, raw, 0o644)
}

func runDenylistBundle(args []string) error {
	fs := flag.NewFlagSet("denylist-bundle", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var inputs []string
	fs.Func("in", "signed CBOR denylist record (repeatable)", func(v string) error {
		if v != "" {
			inputs = append(inputs, v)
		}
		return nil
	})
	var auditors []string
	fs.Func("auditor", "trusted auditor node id (repeatable)", func(v string) error {
		if v != "" {
			auditors = append(auditors, v)
		}
		return nil
	})
	out := fs.String("out", "", "output canonical CBOR denylist publication bundle")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(inputs) == 0 || len(auditors) == 0 || *out == "" {
		return errors.New("denylist-bundle: at least one -in, -auditor and -out are required")
	}
	records := make([][]byte, 0, len(inputs))
	for _, path := range inputs {
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		records = append(records, raw)
	}
	bundle, err := audit.BuildDenyBundle(records, auditors)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		return err
	}
	return os.WriteFile(*out, bundle, 0o644)
}

func runVerifyDenylistBundle(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("verify-denylist-bundle", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	in := fs.String("in", "", "canonical CBOR denylist publication bundle")
	var auditors []string
	fs.Func("auditor", "trusted auditor node id (repeatable)", func(v string) error {
		if v != "" {
			auditors = append(auditors, v)
		}
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *in == "" || len(auditors) == 0 {
		return errors.New("verify-denylist-bundle: -in and at least one -auditor are required")
	}
	raw, err := os.ReadFile(*in)
	if err != nil {
		return err
	}
	entries, err := audit.DecodeDenyBundle(raw, auditors)
	if err != nil {
		return err
	}
	outEntries := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		outEntries = append(outEntries, map[string]any{
			"auditor": entry.Auditor, "donor": entry.Record.Donor, "lease": entry.Record.Lease,
			"reason": entry.Record.Reason, "evidence_hash": entry.Record.EvidenceHash,
			"time_ms": entry.Record.TimeMs,
		})
	}
	out, err := json.MarshalIndent(map[string]any{
		"ok": true, "count": len(outEntries), "entries": outEntries,
	}, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(out))
	return err
}

func runLogAppend(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("log-append", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", "", "local transparency log directory")
	manifest := fs.String("manifest", "", "manifest digest man:<hex> to append")
	at := fs.String("at", "", "optional RFC3339 timestamp (default now)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" || *manifest == "" {
		return errors.New("log-append: -dir and -manifest are required")
	}
	now := time.Now()
	if *at != "" {
		parsed, err := time.Parse(time.RFC3339, *at)
		if err != nil {
			return errors.New("log-append: invalid -at time")
		}
		now = parsed
	}
	log, err := transparency.OpenLocalLog(*dir)
	if err != nil {
		return err
	}
	idx, err := log.Append(*manifest, now)
	if err != nil {
		return err
	}
	root, err := log.RootHash()
	if err != nil {
		return err
	}
	out, err := json.MarshalIndent(map[string]any{
		"leaf_index": idx, "tree_size": log.TreeSize(), "root_hash": fmt.Sprintf("%x", root),
	}, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(out))
	return err
}

func runLogProof(args []string) error {
	fs := flag.NewFlagSet("log-proof", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", "", "local transparency log directory")
	manifest := fs.String("manifest", "", "manifest digest man:<hex>")
	keyPath := fs.String("key", "", "log hybrid key file (0600)")
	logID := fs.String("log-id", "project-log", "checkpoint log id")
	origin := fs.String("origin", "project/quiltmesh/transparency/v0", "checkpoint origin")
	out := fs.String("out", "", "output inclusion-proof bundle JSON")
	ttl := fs.Duration("ttl", time.Hour, "checkpoint lifetime")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" || *manifest == "" || *keyPath == "" || *out == "" {
		return errors.New("log-proof: -dir, -manifest, -key and -out are required")
	}
	log, err := transparency.OpenLocalLog(*dir)
	if err != nil {
		return err
	}
	signer, err := loadSigner(*keyPath)
	if err != nil {
		return err
	}
	bundle, err := log.ProofBundle(*manifest, *logID, *origin, signer, time.Now(), *ttl)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		return err
	}
	return os.WriteFile(*out, append(raw, '\n'), 0o644)
}

func runUpdateRoots(args []string) error {
	fs := flag.NewFlagSet("update-roots", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var keyPaths []string
	fs.Func("key", "pinned update signer private key file (repeatable; deliver public keys only)", func(v string) error {
		if v != "" {
			keyPaths = append(keyPaths, v)
		}
		return nil
	})
	out := fs.String("out", "", "output update-keys JSON file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(keyPaths) < update.NormalThreshold || *out == "" {
		return errors.New("update-roots: at least two -key plus -out are required")
	}
	keys := make([]provenance.SignerKeys, 0, len(keyPaths))
	seen := map[provenance.SignerKeys]bool{}
	for _, path := range keyPaths {
		s, err := loadSigner(path)
		if err != nil {
			return err
		}
		k := s.Keys()
		if seen[k] {
			return errors.New("update-roots: duplicate signer key")
		}
		seen[k] = true
		keys = append(keys, k)
	}
	raw, err := json.MarshalIndent(map[string]any{"schema": update.SchemaVersion, "update_keys": keys}, "", "  ")
	if err != nil {
		return err
	}
	return writeNew(*out, append(raw, '\n'), 0o644)
}

func runImageRecord(args []string) error {
	fs := flag.NewFlagSet("image-record", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var keyPaths []string
	fs.Func("key", "hybrid signer private key file (repeatable; 2-or-3 threshold keys)", func(v string) error {
		if v != "" {
			keyPaths = append(keyPaths, v)
		}
		return nil
	})
	in := fs.String("in", "", "attested image record JSON file")
	out := fs.String("out", "", "output image-record DSSE envelope file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(keyPaths) < attest.NormalThreshold || *in == "" || *out == "" {
		return errors.New("image-record: at least two -key plus -in and -out are required")
	}
	var rec attest.ImageRecord
	if err := decodeStrictFile(*in, &rec); err != nil {
		return fmt.Errorf("parse image record: %w", err)
	}
	signers := make([]*provenance.Signer, 0, len(keyPaths))
	for _, path := range keyPaths {
		s, err := loadSigner(path)
		if err != nil {
			return err
		}
		signers = append(signers, s)
	}
	env, err := attest.SignImageRecord(signers, &rec)
	if err != nil {
		return err
	}
	return writeEnvelope(*out, env)
}

func runVerifyImagePolicy(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("verify-image-policy", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	in := fs.String("in", "", "attested image policy JSON file")
	image := fs.String("image", "", "image digest sha256:<64 hex>")
	platform := fs.String("platform", "", "attestation platform (e.g. sev-snp, tdx, cc-gpu)")
	at := fs.String("at", "", "optional RFC3339 verification time (default now)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *in == "" || *image == "" || *platform == "" {
		return errors.New("verify-image-policy: -in, -image and -platform are required")
	}
	raw, err := os.ReadFile(*in)
	if err != nil {
		return err
	}
	policy, err := attest.DecodePolicyJSON(raw)
	if err != nil {
		return err
	}
	now := time.Now()
	if *at != "" {
		parsed, err := time.Parse(time.RFC3339, *at)
		if err != nil {
			return errors.New("verify-image-policy: invalid -at time")
		}
		now = parsed
	}
	img, err := policy.Authorize(*image, *platform, now)
	if err != nil {
		return err
	}
	out, err := json.MarshalIndent(map[string]any{
		"ok": true, "image_digest": img.Record.ImageDigest, "platform": img.Record.Platform,
		"rollback_epoch": img.Record.RollbackEpoch, "signed_by_count": len(img.SignedBy),
	}, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(out))
	return err
}

func runVerifyRelayConfig(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("verify-relay-config", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfgPath := fs.String("config", "", "relay config JSON file")
	rootsPath := fs.String("roots", "", "pinned operator-roots JSON file")
	at := fs.String("at", "", "optional RFC3339 verification time (default now)")
	splitTrust := fs.Bool("split-trust", true, "require >=2 independent relay operators not used for compute")
	var computeOps []string
	fs.Func("compute-operator", "compute/donor operator id to check against relay operators (repeatable)", func(v string) error {
		if v != "" {
			computeOps = append(computeOps, v)
		}
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *cfgPath == "" || *rootsPath == "" {
		return errors.New("verify-relay-config: -config and -roots are required")
	}
	cfg, err := relayconfig.LoadConfigFile(*cfgPath)
	if err != nil {
		return err
	}
	roots, err := rolecert.LoadRootsFile(*rootsPath)
	if err != nil {
		return fmt.Errorf("operator roots: %w", err)
	}
	now := time.Now()
	if *at != "" {
		parsed, err := time.Parse(time.RFC3339, *at)
		if err != nil {
			return errors.New("verify-relay-config: invalid -at time")
		}
		now = parsed
	}
	relays, err := relayconfig.ValidateConfig(cfg, roots, now)
	if err != nil {
		return err
	}
	if *splitTrust {
		if err := relayconfig.ValidateUnlinkableSplitTrust(relays, computeOps); err != nil {
			return err
		}
	}
	rows := make([]map[string]any, 0, len(relays))
	for _, r := range relays {
		rows = append(rows, map[string]any{
			"id": r.Entry.ID, "name": r.Entry.Name, "operator": r.Entry.Operator,
			"url": r.Entry.URL, "node_key": r.NodeKeyID,
			"role": r.Certificate.Certificate.Role, "privacy_class": r.Certificate.Certificate.PrivacyClass,
			"retention_days": r.Entry.RetentionDays, "privacy_note_url": r.Entry.PrivacyNoteURL,
			"contact": r.Entry.Contact,
		})
	}
	raw, err := json.MarshalIndent(map[string]any{
		"ok": true, "relay_count": len(relays), "split_trust": *splitTrust, "relays": rows,
	}, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(raw))
	return err
}

func updateDecisionJSON(d update.Decision) map[string]any {
	return map[string]any{
		"state": d.State, "sequence": d.Release.Release.Sequence, "version": d.Release.Release.Version,
		"channel": d.Release.Release.Channel, "emergency": d.Release.Release.Emergency,
		"signed_by_count": len(d.Release.SignedBy), "payload_digest": d.Release.PayloadDigest,
		"install_after": d.InstallAfter,
	}
}

func runUpdateObserve(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("update-observe", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	state := fs.String("state", "", "update manager state JSON file")
	keysPath := fs.String("keys", "", "pinned update-keys JSON file")
	in := fs.String("in", "", "release DSSE envelope file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *state == "" || *keysPath == "" || *in == "" {
		return errors.New("update-observe: -state, -keys and -in are required")
	}
	pinned, err := update.LoadKeysFile(*keysPath)
	if err != nil {
		return fmt.Errorf("update keys: %w", err)
	}
	mgr, err := update.OpenManager(update.ManagerConfig{Path: *state, PinnedKeys: pinned})
	if err != nil {
		return err
	}
	env, err := readEnvelopeFile(*in)
	if err != nil {
		return err
	}
	dec, err := mgr.Observe(env)
	if err != nil {
		return err
	}
	out, err := json.MarshalIndent(updateDecisionJSON(dec), "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(out))
	return err
}

func runUpdateInstall(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("update-install", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	state := fs.String("state", "", "update manager state JSON file")
	keysPath := fs.String("keys", "", "pinned update-keys JSON file")
	in := fs.String("in", "", "release DSSE envelope file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *state == "" || *keysPath == "" || *in == "" {
		return errors.New("update-install: -state, -keys and -in are required")
	}
	pinned, err := update.LoadKeysFile(*keysPath)
	if err != nil {
		return fmt.Errorf("update keys: %w", err)
	}
	mgr, err := update.OpenManager(update.ManagerConfig{Path: *state, PinnedKeys: pinned})
	if err != nil {
		return err
	}
	env, err := readEnvelopeFile(*in)
	if err != nil {
		return err
	}
	dec, err := mgr.MarkInstalled(env)
	if err != nil {
		return err
	}
	out, err := json.MarshalIndent(updateDecisionJSON(dec), "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(out))
	return err
}

func runUpdateStatus(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("update-status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	state := fs.String("state", "", "update manager state JSON file")
	keysPath := fs.String("keys", "", "pinned update-keys JSON file")
	channel := fs.String("channel", "", "optional single channel filter")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *state == "" || *keysPath == "" {
		return errors.New("update-status: -state and -keys are required")
	}
	pinned, err := update.LoadKeysFile(*keysPath)
	if err != nil {
		return fmt.Errorf("update keys: %w", err)
	}
	mgr, err := update.OpenManager(update.ManagerConfig{Path: *state, PinnedKeys: pinned})
	if err != nil {
		return err
	}
	var payload any
	if *channel != "" {
		payload = map[string]any{"channel": *channel, "status": mgr.Status(*channel)}
	} else {
		payload = map[string]any{"channels": mgr.Statuses()}
	}
	out, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(out))
	return err
}

func runCatalogPublish(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("catalog-publish", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	src := fs.String("src", "", "staged signed catalogue directory")
	dest := fs.String("dest", "", "destination published catalogue directory")
	trustRoots := fs.String("trust-roots", "", "pinned index trust-roots JSON")
	logRoots := fs.String("log-roots", "", "pinned transparency log-roots JSON")
	at := fs.String("at", "", "optional RFC3339 verification time (default now)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *src == "" || *dest == "" || *trustRoots == "" || *logRoots == "" {
		return errors.New("catalog-publish: -src, -dest, -trust-roots and -log-roots are required")
	}
	roots, err := catalog.LoadTrustRoots(*trustRoots)
	if err != nil {
		return fmt.Errorf("trust roots: %w", err)
	}
	logs, err := transparency.LoadRootsFile(*logRoots)
	if err != nil {
		return fmt.Errorf("log roots: %w", err)
	}
	now := time.Now()
	if *at != "" {
		parsed, err := time.Parse(time.RFC3339, *at)
		if err != nil {
			return errors.New("catalog-publish: invalid -at time")
		}
		now = parsed
	}
	res, err := catalog.PublishSignedDir(*dest, *src, roots, logs, now)
	if err != nil {
		return err
	}
	out, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(out))
	return err
}

func runVerifyIndexPolicy(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("verify-index-policy", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	in := fs.String("in", "", "index policy JSON file")
	indexID := fs.String("index", "", "optional index id to inspect/load")
	dir := fs.String("dir", "", "optional signed catalogue directory for -index")
	logRootsPath := fs.String("log-roots", "", "optional pinned transparency log-roots JSON (proof-required when -dir is set)")
	at := fs.String("at", "", "optional RFC3339 verification time (default now)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *in == "" {
		return errors.New("verify-index-policy: -in is required")
	}
	policy, err := catalog.LoadPolicyFile(*in)
	if err != nil {
		return err
	}
	now := time.Now()
	if *at != "" {
		parsed, err := time.Parse(time.RFC3339, *at)
		if err != nil {
			return errors.New("verify-index-policy: invalid -at time")
		}
		now = parsed
	}
	out := map[string]any{}
	indexes := make([]map[string]any, 0, len(policy.Indexes))
	for _, e := range policy.Indexes {
		row := map[string]any{
			"id": e.ID, "name": e.Name, "project": e.Project, "trusted": e.Trusted,
			"shared_enabled": e.SharedEnabled, "acknowledged": e.Acknowledged,
		}
		if e.Trusted {
			warning, err := policy.Warning(e.ID)
			if err != nil {
				return err
			}
			row["warning"] = warning
		}
		indexes = append(indexes, row)
	}
	out["indexes"] = indexes
	if *indexID != "" {
		warning, err := policy.Warning(*indexID)
		if err != nil {
			return err
		}
		result := map[string]any{"id": *indexID, "warning": warning}
		if *dir != "" {
			var logs []transparency.LogRoot
			if *logRootsPath != "" {
				logs, err = transparency.LoadRootsFile(*logRootsPath)
				if err != nil {
					return fmt.Errorf("log roots: %w", err)
				}
			}
			entries, hosts, tombstoned, err := policy.LoadIndexDir(*indexID, *dir, logs, now)
			if err != nil {
				return err
			}
			result["entries"] = len(entries)
			result["hosts"] = hosts
			result["tombstoned"] = tombstoned
		}
		out["index"] = result
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(raw))
	return err
}

func runVerifyDenylist(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("verify-denylist", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	in := fs.String("in", "", "signed CBOR denylist record")
	var auditors []string
	fs.Func("auditor", "trusted auditor node id (repeatable)", func(v string) error {
		if v != "" {
			auditors = append(auditors, v)
		}
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *in == "" || len(auditors) == 0 {
		return errors.New("verify-denylist: -in and at least one -auditor are required")
	}
	raw, err := os.ReadFile(*in)
	if err != nil {
		return err
	}
	rec, auditor, err := audit.DecodeVerifiedRecord(raw, auditors)
	if err != nil {
		return err
	}
	out, err := json.MarshalIndent(map[string]any{
		"ok": true, "auditor": auditor, "donor": rec.Donor, "lease": rec.Lease,
		"reason": rec.Reason, "evidence_hash": rec.EvidenceHash, "time_ms": rec.TimeMs,
	}, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(out))
	return err
}
