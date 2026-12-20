package audit

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sort"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
)

const (
	KeysSchemaVersion = 0
	MaxAuditorKeys    = 64
	maxKeysFileBytes  = 64 << 10
)

// ErrInvalidAuditorKeys reports a malformed, empty, duplicated or insecure
// pinned-auditor keys file. Errors never echo file content.
var ErrInvalidAuditorKeys = errors.New("audit: invalid auditor keys file")

// ParseAuditorKeys strict-decodes pinned auditor node ids:
//
//	{"schema":0,"auditor_keys":["ed25519:<base64url>", ...]}
func ParseAuditorKeys(raw []byte) ([]string, error) {
	if len(raw) == 0 || len(raw) > maxKeysFileBytes {
		return nil, ErrInvalidAuditorKeys
	}
	var f struct {
		Schema int      `json:"schema"`
		Keys   []string `json:"auditor_keys"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, ErrInvalidAuditorKeys
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, ErrInvalidAuditorKeys
	}
	if f.Schema != KeysSchemaVersion || len(f.Keys) == 0 || len(f.Keys) > MaxAuditorKeys {
		return nil, ErrInvalidAuditorKeys
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(f.Keys))
	for _, id := range f.Keys {
		if seen[id] {
			return nil, ErrInvalidAuditorKeys
		}
		if _, err := identity.ParseNodeID(id); err != nil {
			return nil, ErrInvalidAuditorKeys
		}
		seen[id] = true
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

// LoadAuditorKeys reads a pinned-auditor keys JSON file. The file must be a
// regular file within the bounded size limit.
func LoadAuditorKeys(path string) ([]string, error) {
	if path == "" {
		return nil, ErrInvalidAuditorKeys
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrInvalidAuditorKeys
	}
	if info.Size() > maxKeysFileBytes {
		return nil, ErrInvalidAuditorKeys
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseAuditorKeys(raw)
}
