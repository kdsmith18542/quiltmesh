package catalog

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transparency"
)

const (
	maxPublishFileBytes = 8 << 20
	maxPublishFiles     = 4096
)

var (
	ErrPublishInvalid = errors.New("catalog publish: invalid source/options")
	ErrPublishCopy    = errors.New("catalog publish: unsafe or oversized file")
)

// PublishResult summarizes one verified signed-catalogue publication.
type PublishResult struct {
	Entries    int      `json:"entries"`
	Tombstones int      `json:"tombstones"`
	Hosts      []string `json:"hosts"`
	Tombstoned []string `json:"tombstoned"`
}

// PublishSignedDir verifies a staged signed catalogue (tiler list, manifests,
// included transparency proof bundles, tombstones) and atomically publishes
// the verified files into dest. The caller must provide pinned index keys and
// pinned transparency-log roots; missing/invalid proofs fail closed. Existing
// dest is only replaced after the new tree is fully verified and copied.
func PublishSignedDir(dest, src string, roots []provenance.SignerKeys, logRoots []transparency.LogRoot, now time.Time) (PublishResult, error) {
	if strings.TrimSpace(dest) == "" || strings.TrimSpace(src) == "" {
		return PublishResult{}, ErrPublishInvalid
	}
	if len(roots) == 0 || len(logRoots) == 0 {
		return PublishResult{}, ErrPublishInvalid
	}
	absSrc, err := filepath.Abs(src)
	if err != nil {
		return PublishResult{}, ErrPublishInvalid
	}
	absDest, err := filepath.Abs(dest)
	if err != nil {
		return PublishResult{}, ErrPublishInvalid
	}
	if absSrc == absDest {
		return PublishResult{}, ErrPublishInvalid
	}
	srcInfo, err := os.Lstat(absSrc)
	if err != nil || !srcInfo.IsDir() || srcInfo.Mode()&os.ModeSymlink != 0 {
		return PublishResult{}, ErrPublishInvalid
	}
	if now.IsZero() {
		now = time.Now()
	}
	// Verify the entire staged catalogue before touching dest.
	entries, hosts, tombstoned, err := LoadSignedDirWithProofs(absSrc, roots, logRoots, now)
	if err != nil {
		return PublishResult{}, err
	}
	parent := filepath.Dir(absDest)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return PublishResult{}, err
	}
	stage, err := os.MkdirTemp(parent, ".catalog-publish-*")
	if err != nil {
		return PublishResult{}, err
	}
	if err := os.Chmod(stage, 0o755); err != nil {
		_ = os.RemoveAll(stage)
		return PublishResult{}, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stage)
		}
	}()
	if err := copyPublishFile(filepath.Join(absSrc, "tiler-list.json"), filepath.Join(stage, "tiler-list.json")); err != nil {
		return PublishResult{}, err
	}
	// Copy validated manifests and their proof bundles.
	manifestDir := filepath.Join(absSrc, "manifests")
	manifestOut := filepath.Join(stage, "manifests")
	if err := os.MkdirAll(manifestOut, 0o755); err != nil {
		return PublishResult{}, err
	}
	mdirents, err := os.ReadDir(manifestDir)
	if err != nil {
		return PublishResult{}, fmt.Errorf("catalog publish: %w", err)
	}
	if len(mdirents) > maxPublishFiles {
		return PublishResult{}, ErrPublishInvalid
	}
	for _, de := range mdirents {
		name := de.Name()
		if de.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		if de.Type()&os.ModeSymlink != 0 {
			return PublishResult{}, ErrPublishCopy
		}
		if strings.HasSuffix(name, ".proof.json") {
			continue
		}
		if err := copyPublishFile(filepath.Join(manifestDir, name), filepath.Join(manifestOut, name)); err != nil {
			return PublishResult{}, err
		}
		proofName := name + ".proof.json"
		if _, err := os.Lstat(filepath.Join(manifestDir, proofName)); err != nil {
			return PublishResult{}, err
		}
		if err := copyPublishFile(filepath.Join(manifestDir, proofName), filepath.Join(manifestOut, proofName)); err != nil {
			return PublishResult{}, err
		}
	}
	// Copy verified tombstones if present.
	tombDir := filepath.Join(absSrc, "tombstones")
	if tdirents, err := os.ReadDir(tombDir); err == nil {
		tombOut := filepath.Join(stage, "tombstones")
		if err := os.MkdirAll(tombOut, 0o755); err != nil {
			return PublishResult{}, err
		}
		if len(tdirents) > maxPublishFiles {
			return PublishResult{}, ErrPublishInvalid
		}
		for _, de := range tdirents {
			name := de.Name()
			if de.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
				continue
			}
			if de.Type()&os.ModeSymlink != 0 {
				return PublishResult{}, ErrPublishCopy
			}
			if err := copyPublishFile(filepath.Join(tombDir, name), filepath.Join(tombOut, name)); err != nil {
				return PublishResult{}, err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return PublishResult{}, err
	}
	// Atomic-ish replace: move old dest aside, rename staged tree in, then
	// remove backup; restore old dest if rename fails.
	var backup string
	if _, err := os.Lstat(absDest); err == nil {
		var rnd [8]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return PublishResult{}, err
		}
		backup = absDest + ".old-" + hex.EncodeToString(rnd[:])
		if err := os.Rename(absDest, backup); err != nil {
			return PublishResult{}, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return PublishResult{}, err
	}
	if err := os.Rename(stage, absDest); err != nil {
		if backup != "" {
			_ = os.Rename(backup, absDest)
		}
		return PublishResult{}, err
	}
	cleanup = false
	if backup != "" {
		_ = os.RemoveAll(backup)
	}
	sort.Strings(hosts)
	sort.Strings(tombstoned)
	return PublishResult{
		Entries: len(entries), Tombstones: len(tombstoned), Hosts: hosts, Tombstoned: tombstoned,
	}, nil
}

func copyPublishFile(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > maxPublishFileBytes {
		return ErrPublishCopy
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(out, io.LimitReader(in, maxPublishFileBytes+1))
	if copyErr == nil && n > maxPublishFileBytes {
		copyErr = ErrPublishCopy
	}
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Chmod(dst, 0o644)
}
