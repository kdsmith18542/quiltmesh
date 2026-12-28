// qm-sign is an operator CLI for Quiltmesh provenance artefacts: hybrid
// Ed25519+ML-DSA-65 key files, signed manifests, signed tiler lists and signed
// tombstones. Production key custody (06 #13) is still an operational policy;
// this tool only uses operator-provided local key files.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transparency"
)

const version = "0.1.0"

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "qm-sign:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return usageError()
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(stdout, "qm-sign", version)
		return nil
	case "keygen":
		return runKeygen(args[1:], stdout)
	case "manifest":
		return runManifest(args[1:])
	case "tiler-list":
		return runTilerList(args[1:])
	case "catalogue":
		return runCatalogue(args[1:])
	case "tombstone":
		return runTombstone(args[1:])
	case "role-cert":
		return runRoleCert(args[1:])
	case "role-revoke":
		return runRoleRevoke(args[1:])
	case "verify-role-cert":
		return runVerifyRoleCert(args[1:], stdout)
	case "verify-inclusion":
		return runVerifyInclusion(args[1:], stdout)
	case "release":
		return runRelease(args[1:])
	case "verify-update":
		return runVerifyUpdate(args[1:], stdout)
	case "denylist":
		return runDenylist(args[1:])
	case "verify-denylist":
		return runVerifyDenylist(args[1:], stdout)
	case "denylist-bundle":
		return runDenylistBundle(args[1:])
	case "verify-denylist-bundle":
		return runVerifyDenylistBundle(args[1:], stdout)
	case "log-append":
		return runLogAppend(args[1:], stdout)
	case "log-proof":
		return runLogProof(args[1:])
	case "update-roots":
		return runUpdateRoots(args[1:])
	case "update-observe":
		return runUpdateObserve(args[1:], stdout)
	case "update-install":
		return runUpdateInstall(args[1:], stdout)
	case "update-status":
		return runUpdateStatus(args[1:], stdout)
	case "catalog-publish":
		return runCatalogPublish(args[1:], stdout)
	case "verify-index-policy":
		return runVerifyIndexPolicy(args[1:], stdout)
	case "verify-relay-config":
		return runVerifyRelayConfig(args[1:], stdout)
	case "image-record":
		return runImageRecord(args[1:])
	case "verify-image-policy":
		return runVerifyImagePolicy(args[1:], stdout)
	default:
		return usageError()
	}
}

func usageError() error {
	return errors.New("usage: qm-sign <keygen|manifest|tiler-list|catalogue|tombstone|role-cert|role-revoke|verify-role-cert|verify-inclusion|release|verify-update|denylist|verify-denylist|denylist-bundle|verify-denylist-bundle|log-append|log-proof|update-roots|update-observe|update-install|update-status|catalog-publish|verify-index-policy|verify-relay-config|image-record|verify-image-policy|version> [flags]")
}

func runKeygen(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	out := fs.String("out", "", "private key file to create (0600)")
	trustRoot := fs.String("trust-root", "", "optional trust-roots JSON file for this key as index key")
	operatorRoots := fs.String("operator-roots", "", "optional operator-roots JSON file for this key as a project operator root")
	transparencyRoots := fs.String("transparency-roots", "", "optional transparency log-roots JSON file for this key as a project log")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("keygen: -out is required")
	}
	signer, err := provenance.GenerateSigner(nil)
	if err != nil {
		return err
	}
	raw, err := provenance.EncodeSigner(signer)
	if err != nil {
		return err
	}
	if err := writeNew(*out, raw, 0o600); err != nil {
		return fmt.Errorf("write key: %w", err)
	}
	keys := signer.Keys()
	pubJSON, err := json.MarshalIndent(keys, "", "  ")
	if err != nil {
		return err
	}
	if *trustRoot != "" {
		rootsJSON, err := json.MarshalIndent(map[string]any{
			"index_keys": []provenance.SignerKeys{keys},
		}, "", "  ")
		if err != nil {
			return err
		}
		if err := writeNew(*trustRoot, append(rootsJSON, '\n'), 0o644); err != nil {
			_ = os.Remove(*out)
			return fmt.Errorf("write trust roots: %w", err)
		}
	}
	if *operatorRoots != "" {
		rootsJSON, err := json.MarshalIndent(map[string]any{
			"schema": 0,
			"operator_roots": []map[string]any{{
				"name":    "project",
				"project": true,
				"keys":    keys,
			}},
		}, "", "  ")
		if err != nil {
			return err
		}
		if err := writeNew(*operatorRoots, append(rootsJSON, '\n'), 0o644); err != nil {
			_ = os.Remove(*out)
			return fmt.Errorf("write operator roots: %w", err)
		}
	}
	if *transparencyRoots != "" {
		rootsJSON, err := json.MarshalIndent(map[string]any{
			"schema": 0,
			"logs": []transparency.LogRoot{{
				Name:   "project-log",
				LogID:  "project-log",
				Origin: "project/quiltmesh/transparency/v0",
				Keys:   keys,
			}},
		}, "", "  ")
		if err != nil {
			return err
		}
		if err := writeNew(*transparencyRoots, append(rootsJSON, '\n'), 0o644); err != nil {
			_ = os.Remove(*out)
			return fmt.Errorf("write transparency roots: %w", err)
		}
	}
	fmt.Fprintln(stdout, string(pubJSON))
	return nil
}

func runManifest(args []string) error {
	keyPath, inPath, outPath, err := parseSignFlags("manifest", args)
	if err != nil {
		return err
	}
	signer, err := loadSigner(keyPath)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(inPath)
	if err != nil {
		return err
	}
	var m manifest.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("parse manifest: %w", err)
	}
	env, err := provenance.SignManifest(signer, &m)
	if err != nil {
		return err
	}
	return writeEnvelope(outPath, env)
}

func runTilerList(args []string) error {
	keyPath, inPath, outPath, err := parseSignFlags("tiler-list", args)
	if err != nil {
		return err
	}
	signer, err := loadSigner(keyPath)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(inPath)
	if err != nil {
		return err
	}
	var list provenance.TilerList
	if err := json.Unmarshal(raw, &list); err != nil {
		return fmt.Errorf("parse tiler list: %w", err)
	}
	env, err := provenance.SignTilerList(signer, &list)
	if err != nil {
		return err
	}
	return writeEnvelope(outPath, env)
}

func runCatalogue(args []string) error {
	keyPath, inPath, outPath, err := parseSignFlags("catalogue", args)
	if err != nil {
		return err
	}
	signer, err := loadSigner(keyPath)
	if err != nil {
		return err
	}
	var c catalog.Catalogue
	if err := decodeStrictFile(inPath, &c); err != nil {
		return fmt.Errorf("parse catalogue: %w", err)
	}
	env, err := catalog.SignCatalogue(signer, &c)
	if err != nil {
		return err
	}
	return writeEnvelope(outPath, env)
}

func runTombstone(args []string) error {
	keyPath, inPath, outPath, err := parseSignFlags("tombstone", args)
	if err != nil {
		return err
	}
	signer, err := loadSigner(keyPath)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(inPath)
	if err != nil {
		return err
	}
	var tomb provenance.Tombstone
	if err := json.Unmarshal(raw, &tomb); err != nil {
		return fmt.Errorf("parse tombstone: %w", err)
	}
	env, err := provenance.SignTombstone(signer, &tomb)
	if err != nil {
		return err
	}
	return writeEnvelope(outPath, env)
}

func decodeStrictFile(path string, dst any) error {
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

func runRoleCert(args []string) error {
	keyPath, inPath, outPath, err := parseSignFlags("role-cert", args)
	if err != nil {
		return err
	}
	signer, err := loadSigner(keyPath)
	if err != nil {
		return err
	}
	var cert rolecert.Certificate
	if err := decodeStrictFile(inPath, &cert); err != nil {
		return fmt.Errorf("parse role certificate: %w", err)
	}
	env, err := rolecert.SignCertificate(signer, &cert)
	if err != nil {
		return err
	}
	return writeEnvelope(outPath, env)
}

func runRoleRevoke(args []string) error {
	keyPath, inPath, outPath, err := parseSignFlags("role-revoke", args)
	if err != nil {
		return err
	}
	signer, err := loadSigner(keyPath)
	if err != nil {
		return err
	}
	var list rolecert.RevocationList
	if err := decodeStrictFile(inPath, &list); err != nil {
		return fmt.Errorf("parse revocation list: %w", err)
	}
	env, err := rolecert.SignRevocationList(signer, &list)
	if err != nil {
		return err
	}
	return writeEnvelope(outPath, env)
}

func readEnvelopeFile(path string) (*provenance.Envelope, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var env provenance.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, errors.New("invalid DSSE envelope JSON")
	}
	return &env, nil
}

func runVerifyRoleCert(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("verify-role-cert", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	in := fs.String("in", "", "role certificate DSSE envelope")
	rootsPath := fs.String("roots", "", "operator-roots JSON file")
	var revPaths []string
	fs.Func("revocation", "signed revocation-list DSSE envelope (repeatable)", func(v string) error {
		if v != "" {
			revPaths = append(revPaths, v)
		}
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *in == "" || *rootsPath == "" {
		return errors.New("verify-role-cert: -in and -roots are required")
	}
	roots, err := rolecert.LoadRootsFile(*rootsPath)
	if err != nil {
		return fmt.Errorf("operator roots: %w", err)
	}
	env, err := readEnvelopeFile(*in)
	if err != nil {
		return err
	}
	revEnvs := make([]*provenance.Envelope, 0, len(revPaths))
	for _, path := range revPaths {
		rev, err := readEnvelopeFile(path)
		if err != nil {
			return err
		}
		revEnvs = append(revEnvs, rev)
	}
	v, err := rolecert.VerifyCertificateWithRevocations(env, roots, revEnvs, time.Now())
	if err != nil {
		return err
	}
	out, err := json.MarshalIndent(map[string]any{
		"role":           v.Certificate.Role,
		"node_key":       v.NodeKeyID(),
		"root":           v.Root.Name,
		"project":        v.Root.Project,
		"privacy_class":  v.Certificate.PrivacyClass,
		"capabilities":   v.Certificate.Capabilities,
		"serial":         v.Certificate.Serial,
		"issued_at":      v.Certificate.IssuedAt,
		"expires_at":     v.Certificate.ExpiresAt,
		"revocation_ref": v.Certificate.RevocationRef,
	}, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(out))
	return err
}

func runVerifyInclusion(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("verify-inclusion", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	proofPath := fs.String("proof", "", "manifest inclusion-proof bundle JSON")
	logRootsPath := fs.String("log-roots", "", "pinned transparency log-roots JSON file")
	manifestDigest := fs.String("manifest", "", "optional expected manifest digest (man:<hex>)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *proofPath == "" || *logRootsPath == "" {
		return errors.New("verify-inclusion: -proof and -log-roots are required")
	}
	roots, err := transparency.LoadRootsFile(*logRootsPath)
	if err != nil {
		return fmt.Errorf("transparency log roots: %w", err)
	}
	now := time.Now()
	if err := transparency.VerifyManifestProofFile(*proofPath, *manifestDigest, roots, now); err != nil {
		return err
	}
	raw, err := os.ReadFile(*proofPath)
	if err != nil {
		return err
	}
	proof, err := transparency.DecodeProof(raw)
	if err != nil {
		return err
	}
	out, err := json.MarshalIndent(map[string]any{
		"ok":         true,
		"manifest":   proof.Manifest,
		"log_id":     proof.LogID,
		"leaf_index": proof.LeafIndex,
		"tree_size":  proof.TreeSize,
	}, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(out))
	return err
}

func parseSignFlags(name string, args []string) (keyPath, inPath, outPath string, err error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	key := fs.String("key", "", "private key file")
	in := fs.String("in", "", "input JSON file")
	out := fs.String("out", "", "output DSSE envelope file")
	if err := fs.Parse(args); err != nil {
		return "", "", "", err
	}
	if *key == "" || *in == "" || *out == "" {
		return "", "", "", fmt.Errorf("%s: -key, -in and -out are required", name)
	}
	return *key, *in, *out, nil
}

func loadSigner(path string) (*provenance.Signer, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !securefile.Private(path, st) {
		return nil, fmt.Errorf("private key file %s is group/world accessible (mode %o); chmod 600 it", path, st.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return provenance.DecodeSigner(raw)
}

func writeNew(path string, raw []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if mode&0o077 == 0 {
		if err := securefile.Restrict(path); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return err
		}
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}

func writeEnvelope(path string, env *provenance.Envelope) error {
	raw, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}
