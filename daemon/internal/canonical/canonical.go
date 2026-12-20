// Package canonical provides deterministic JSON encoding used for signed
// manifest payloads and descriptor digests.
package canonical

import (
	"encoding/json"
	"strings"
)

// JSON emits deterministic canonical JSON: sorted object keys, no HTML
// escaping, no trailing newline.
func JSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return nil, err
	}
	var out strings.Builder
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(generic); err != nil {
		return nil, err
	}
	return []byte(strings.TrimRight(out.String(), "\n")), nil
}
