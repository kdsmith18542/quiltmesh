package audit

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseAndLoadAuditorKeys(t *testing.T) {
	_, _, a := testKey(t)
	_, _, b := testKey(t)
	if a > b {
		a, b = b, a
	}
	raw := []byte(`{"schema":0,"auditor_keys":["` + b + `","` + a + `"]}`)
	keys, err := ParseAuditorKeys(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[0] != a || keys[1] != b {
		t.Fatalf("keys = %v", keys)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "auditors.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadAuditorKeys(path)
	if err != nil || len(loaded) != 2 {
		t.Fatalf("load = %v err=%v", loaded, err)
	}
	for name, bad := range map[string]string{
		"empty":      `{"schema":0,"auditor_keys":[]}`,
		"unknown":    `{"schema":0,"auditor_keys":["` + a + `"],"extra":1}`,
		"trailing":   `{"schema":0,"auditor_keys":["` + a + `"]} {}`,
		"schema":     `{"schema":1,"auditor_keys":["` + a + `"]}`,
		"duplicate":  `{"schema":0,"auditor_keys":["` + a + `","` + a + `"]}`,
		"bad id":     `{"schema":0,"auditor_keys":["not-a-node-id"]}`,
		"bad json":   `{`,
		"empty file": ``,
	} {
		if _, err := ParseAuditorKeys([]byte(bad)); !errors.Is(err, ErrInvalidAuditorKeys) {
			t.Fatalf("%s error = %v", name, err)
		}
	}
	if _, err := LoadAuditorKeys(""); !errors.Is(err, ErrInvalidAuditorKeys) {
		t.Fatalf("empty path error = %v", err)
	}
	if _, err := LoadAuditorKeys(dir); !errors.Is(err, ErrInvalidAuditorKeys) {
		t.Fatalf("directory path error = %v", err)
	}
	if _, err := ParseAuditorKeys([]byte(strings.Repeat(" ", maxKeysFileBytes+1))); !errors.Is(err, ErrInvalidAuditorKeys) {
		t.Fatalf("oversize error = %v", err)
	}
}
