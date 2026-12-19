package reciprocity

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"unicode/utf8"
)

// Minimal deterministic CBOR (RFC 8949 §4.2) used by v1 receipts. Receipts
// only contain unsigned/positive integers, text strings, byte strings, a
// two-element uint array and a flat text-keyed map; indefinite lengths, tags,
// floats and other CBOR features are rejected.

const (
	maxCBORDepth = 4
	maxCBORItems = 64
)

type cborEntry struct {
	key   string
	value []byte
}

func cborHead(major byte, n uint64) []byte {
	switch {
	case n < 24:
		return []byte{major<<5 | byte(n)}
	case n <= 0xff:
		return []byte{major<<5 | 24, byte(n)}
	case n <= 0xffff:
		b := make([]byte, 3)
		b[0] = major<<5 | 25
		binary.BigEndian.PutUint16(b[1:], uint16(n))
		return b
	case n <= 0xffffffff:
		b := make([]byte, 5)
		b[0] = major<<5 | 26
		binary.BigEndian.PutUint32(b[1:], uint32(n))
		return b
	default:
		b := make([]byte, 9)
		b[0] = major<<5 | 27
		binary.BigEndian.PutUint64(b[1:], n)
		return b
	}
}

func cborUint(n uint64) []byte { return cborHead(0, n) }

func cborText(s string) []byte {
	out := make([]byte, 0, len(s)+9)
	out = append(out, cborHead(3, uint64(len(s)))...)
	out = append(out, s...)
	return out
}

func cborBytes(b []byte) []byte {
	out := make([]byte, 0, len(b)+9)
	out = append(out, cborHead(2, uint64(len(b)))...)
	out = append(out, b...)
	return out
}

func cborArray(items ...[]byte) []byte {
	out := cborHead(4, uint64(len(items)))
	for _, item := range items {
		out = append(out, item...)
	}
	return out
}

func encodeCBORMap(entries []cborEntry) ([]byte, error) {
	type encodedEntry struct {
		key   []byte
		value []byte
	}
	seen := map[string]bool{}
	out := make([]encodedEntry, 0, len(entries))
	for _, e := range entries {
		if seen[e.key] {
			return nil, fmt.Errorf("duplicate CBOR map key %q", e.key)
		}
		seen[e.key] = true
		out = append(out, encodedEntry{key: cborText(e.key), value: e.value})
	}
	sort.Slice(out, func(i, j int) bool {
		return bytes.Compare(out[i].key, out[j].key) < 0
	})
	buf := cborHead(5, uint64(len(out)))
	for _, e := range out {
		buf = append(buf, e.key...)
		buf = append(buf, e.value...)
	}
	return buf, nil
}

func readCBORHead(data []byte) (major byte, n uint64, rest []byte, err error) {
	if len(data) == 0 {
		return 0, 0, nil, errors.New("truncated CBOR")
	}
	b := data[0]
	major = b >> 5
	ai := b & 0x1f
	rest = data[1:]
	switch {
	case ai < 24:
		return major, uint64(ai), rest, nil
	case ai == 24:
		if len(rest) < 1 {
			return 0, 0, nil, errors.New("truncated CBOR head")
		}
		return major, uint64(rest[0]), rest[1:], nil
	case ai == 25:
		if len(rest) < 2 {
			return 0, 0, nil, errors.New("truncated CBOR head")
		}
		return major, uint64(binary.BigEndian.Uint16(rest[:2])), rest[2:], nil
	case ai == 26:
		if len(rest) < 4 {
			return 0, 0, nil, errors.New("truncated CBOR head")
		}
		return major, uint64(binary.BigEndian.Uint32(rest[:4])), rest[4:], nil
	case ai == 27:
		if len(rest) < 8 {
			return 0, 0, nil, errors.New("truncated CBOR head")
		}
		return major, binary.BigEndian.Uint64(rest[:8]), rest[8:], nil
	default:
		// 28-30 reserved; 31 is indefinite length (forbidden by deterministic
		// encoding and unnecessary for receipts).
		return 0, 0, nil, errors.New("unsupported CBOR additional info")
	}
}

func parseCBORValue(data []byte, depth int, limit int) (any, []byte, error) {
	if depth > maxCBORDepth {
		return nil, nil, errors.New("CBOR nesting too deep")
	}
	major, n, rest, err := readCBORHead(data)
	if err != nil {
		return nil, nil, err
	}
	switch major {
	case 0:
		return n, rest, nil
	case 1:
		if n > math.MaxInt64 {
			return nil, nil, errors.New("CBOR negative integer out of range")
		}
		return -1 - int64(n), rest, nil
	case 2:
		if n > uint64(len(rest)) || int(n) > limit {
			return nil, nil, errors.New("CBOR byte string out of bounds")
		}
		out := append([]byte(nil), rest[:n]...)
		return out, rest[n:], nil
	case 3:
		if n > uint64(len(rest)) || int(n) > limit {
			return nil, nil, errors.New("CBOR text string out of bounds")
		}
		raw := rest[:n]
		if !utf8.Valid(raw) {
			return nil, nil, errors.New("invalid UTF-8 in CBOR text")
		}
		return string(raw), rest[n:], nil
	case 4:
		if n > maxCBORItems {
			return nil, nil, errors.New("CBOR array too large")
		}
		arr := make([]any, 0, n)
		cur := rest
		for i := uint64(0); i < n; i++ {
			var v any
			v, cur, err = parseCBORValue(cur, depth+1, limit)
			if err != nil {
				return nil, nil, err
			}
			arr = append(arr, v)
		}
		return arr, cur, nil
	case 5:
		if n > maxCBORItems {
			return nil, nil, errors.New("CBOR map too large")
		}
		m := make(map[string]any, n)
		cur := rest
		for i := uint64(0); i < n; i++ {
			var kv any
			kv, cur, err = parseCBORValue(cur, depth+1, limit)
			if err != nil {
				return nil, nil, err
			}
			key, ok := kv.(string)
			if !ok {
				return nil, nil, errors.New("CBOR map key must be a text string")
			}
			if _, exists := m[key]; exists {
				return nil, nil, fmt.Errorf("duplicate CBOR map key %q", key)
			}
			var val any
			val, cur, err = parseCBORValue(cur, depth+1, limit)
			if err != nil {
				return nil, nil, err
			}
			m[key] = val
		}
		return m, cur, nil
	case 6:
		return nil, nil, errors.New("CBOR tags are not allowed")
	default:
		return nil, nil, errors.New("unsupported CBOR type")
	}
}
