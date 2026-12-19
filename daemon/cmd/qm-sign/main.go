// qm-sign is an operator CLI for Quiltmesh provenance artefacts: hybrid
// Ed25519+ML-DSA-65 key files, signed manifests, signed tiler lists and signed
// tombstones. Production key custody (06 #13) is still an operational policy;
// this tool only uses operator-provided local key files.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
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
	case "tombstone":
		return runTombstone(args[1:])
	default:
		return usageError()
	}
}

func usageError() error {
	return errors.New("usage: qm-sign <keygen|manifest|tiler-list|tombstone|version> [flags]")
}

func runKeygen(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	out := fs.String("out", "", "private key file to create (0600)")
	trustRoot := fs.String("trust-root", "", "optional trust-roots JSON file for this key as index key")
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
