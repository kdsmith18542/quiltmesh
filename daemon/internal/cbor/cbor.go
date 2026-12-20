// Package cbor provides a small deterministic CBOR codec (RFC 8949 §4.2)
// used by Phase 3 protocol/document primitives. It supports unsigned and
// negative integers, byte/text strings, arrays, text-keyed maps, booleans and
// null; tags, floats, indefinite lengths, non-minimal integer heads,
// duplicate/unsorted map keys and trailing bytes are rejected.
package cbor

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"sort"
	"unicode/utf8"
)

const (
	MaxDepth = 8
	MaxItems = 2048
	MaxBytes = 4 << 20
)

var (
	ErrTruncated    = errors.New("cbor: truncated input")
	ErrNonCanonical = errors.New("cbor: non-canonical encoding")
	ErrUnsupported  = errors.New("cbor: unsupported type")
	ErrBounds       = errors.New("cbor: value exceeds limits")
)

func appendHead(out []byte, major byte, n uint64) []byte {
	switch {
	case n < 24:
		return append(out, major<<5|byte(n))
	case n <= 0xff:
		return append(out, major<<5|24, byte(n))
	case n <= 0xffff:
		out = append(out, major<<5|25, 0, 0)
		binary.BigEndian.PutUint16(out[len(out)-2:], uint16(n))
		return out
	case n <= 0xffffffff:
		out = append(out, major<<5|26, 0, 0, 0, 0)
		binary.BigEndian.PutUint32(out[len(out)-4:], uint32(n))
		return out
	default:
		out = append(out, major<<5|27, 0, 0, 0, 0, 0, 0, 0, 0)
		binary.BigEndian.PutUint64(out[len(out)-8:], n)
		return out
	}
}

type encoder struct {
	buf []byte
}

func (e *encoder) value(v any, depth int) error {
	if depth > MaxDepth {
		return ErrBounds
	}
	switch x := v.(type) {
	case nil:
		e.buf = append(e.buf, 0xf6)
	case bool:
		if x {
			e.buf = append(e.buf, 0xf5)
		} else {
			e.buf = append(e.buf, 0xf4)
		}
	case uint64:
		e.buf = appendHead(e.buf, 0, x)
	case uint32:
		e.buf = appendHead(e.buf, 0, uint64(x))
	case uint16:
		e.buf = appendHead(e.buf, 0, uint64(x))
	case uint8:
		e.buf = appendHead(e.buf, 0, uint64(x))
	case uint:
		e.buf = appendHead(e.buf, 0, uint64(x))
	case int:
		if x < 0 {
			return e.value(int64(x), depth)
		}
		e.buf = appendHead(e.buf, 0, uint64(x))
	case int64:
		if x >= 0 {
			e.buf = appendHead(e.buf, 0, uint64(x))
		} else {
			e.buf = appendHead(e.buf, 1, uint64(-1-x))
		}
	case string:
		if !utf8.ValidString(x) {
			return ErrUnsupported
		}
		e.buf = appendHead(e.buf, 3, uint64(len(x)))
		e.buf = append(e.buf, x...)
	case []byte:
		e.buf = appendHead(e.buf, 2, uint64(len(x)))
		e.buf = append(e.buf, x...)
	case []any:
		if len(x) > MaxItems {
			return ErrBounds
		}
		e.buf = appendHead(e.buf, 4, uint64(len(x)))
		for _, item := range x {
			if err := e.value(item, depth+1); err != nil {
				return err
			}
		}
	case map[string]any:
		if len(x) > MaxItems {
			return ErrBounds
		}
		type kv struct {
			encKey []byte
			value  any
		}
		items := make([]kv, 0, len(x))
		for k, val := range x {
			if !utf8.ValidString(k) || len(k) > MaxBytes {
				return ErrBounds
			}
			var kb encoder
			kb.buf = appendHead(kb.buf, 3, uint64(len(k)))
			kb.buf = append(kb.buf, k...)
			items = append(items, kv{encKey: kb.buf, value: val})
		}
		sort.Slice(items, func(i, j int) bool { return bytes.Compare(items[i].encKey, items[j].encKey) < 0 })
		e.buf = appendHead(e.buf, 5, uint64(len(items)))
		for _, item := range items {
			e.buf = append(e.buf, item.encKey...)
			if err := e.value(item.value, depth+1); err != nil {
				return err
			}
		}
	default:
		return ErrUnsupported
	}
	return nil
}

// Encode returns deterministic CBOR for v.
func Encode(v any) ([]byte, error) {
	var e encoder
	if err := e.value(v, 0); err != nil {
		return nil, err
	}
	if len(e.buf) > MaxBytes {
		return nil, ErrBounds
	}
	return e.buf, nil
}

// EncodeMap is a convenience helper that encodes a text-keyed map.
func EncodeMap(m map[string]any) ([]byte, error) { return Encode(m) }

type decoder struct {
	data  []byte
	pos   int
	max   int
	items int
}

func (d *decoder) head() (byte, uint64, error) {
	if d.pos >= len(d.data) {
		return 0, 0, ErrTruncated
	}
	b := d.data[d.pos]
	d.pos++
	major := b >> 5
	ai := b & 0x1f
	if ai < 24 {
		return major, uint64(ai), nil
	}
	need := 0
	switch ai {
	case 24:
		need = 1
	case 25:
		need = 2
	case 26:
		need = 4
	case 27:
		need = 8
	default:
		return 0, 0, ErrNonCanonical
	}
	if len(d.data)-d.pos < need {
		return 0, 0, ErrTruncated
	}
	var n uint64
	switch need {
	case 1:
		n = uint64(d.data[d.pos])
		if n < 24 {
			return 0, 0, ErrNonCanonical
		}
	case 2:
		n = uint64(binary.BigEndian.Uint16(d.data[d.pos : d.pos+2]))
		if n <= 0xff {
			return 0, 0, ErrNonCanonical
		}
	case 4:
		n = uint64(binary.BigEndian.Uint32(d.data[d.pos : d.pos+4]))
		if n <= 0xffff {
			return 0, 0, ErrNonCanonical
		}
	case 8:
		n = binary.BigEndian.Uint64(d.data[d.pos : d.pos+8])
		if n <= 0xffffffff {
			return 0, 0, ErrNonCanonical
		}
	}
	d.pos += need
	return major, n, nil
}

func (d *decoder) readLen(n uint64) (int, error) {
	if n > uint64(d.max) || n > uint64(len(d.data)-d.pos) {
		return 0, ErrBounds
	}
	return int(n), nil
}

func (d *decoder) value(depth int) (any, error) {
	if depth > MaxDepth {
		return nil, ErrBounds
	}
	d.items++
	if d.items > MaxItems {
		return nil, ErrBounds
	}
	major, n, err := d.head()
	if err != nil {
		return nil, err
	}
	switch major {
	case 0:
		return n, nil
	case 1:
		if n > math.MaxInt64 {
			return nil, ErrBounds
		}
		return -1 - int64(n), nil
	case 2:
		l, err := d.readLen(n)
		if err != nil {
			return nil, err
		}
		out := append([]byte(nil), d.data[d.pos:d.pos+l]...)
		d.pos += l
		return out, nil
	case 3:
		l, err := d.readLen(n)
		if err != nil {
			return nil, err
		}
		raw := d.data[d.pos : d.pos+l]
		if !utf8.Valid(raw) {
			return nil, ErrUnsupported
		}
		d.pos += l
		return string(raw), nil
	case 4:
		if n > MaxItems {
			return nil, ErrBounds
		}
		out := make([]any, 0, n)
		for i := uint64(0); i < n; i++ {
			item, err := d.value(depth + 1)
			if err != nil {
				return nil, err
			}
			out = append(out, item)
		}
		return out, nil
	case 5:
		if n > MaxItems {
			return nil, ErrBounds
		}
		out := make(map[string]any, n)
		var prev []byte
		for i := uint64(0); i < n; i++ {
			keyStart := d.pos
			kv, err := d.value(depth + 1)
			if err != nil {
				return nil, err
			}
			key, ok := kv.(string)
			if !ok {
				return nil, ErrUnsupported
			}
			rawKey := d.data[keyStart:d.pos]
			if prev != nil && bytes.Compare(prev, rawKey) >= 0 {
				return nil, ErrNonCanonical
			}
			prev = append(prev[:0], rawKey...)
			if _, dup := out[key]; dup {
				return nil, ErrNonCanonical
			}
			val, err := d.value(depth + 1)
			if err != nil {
				return nil, err
			}
			out[key] = val
		}
		return out, nil
	case 7:
		if n == 20 {
			return false, nil
		}
		if n == 21 {
			return true, nil
		}
		if n == 22 {
			return nil, nil
		}
		return nil, ErrUnsupported
	default:
		return nil, ErrUnsupported
	}
}

// Decode strictly decodes one deterministic CBOR value with no trailing bytes.
func Decode(data []byte) (any, error) {
	return DecodeLimit(data, MaxBytes)
}

// DecodeLimit decodes one value with a caller-provided input limit.
func DecodeLimit(data []byte, max int) (any, error) {
	if max <= 0 || max > MaxBytes {
		max = MaxBytes
	}
	if len(data) > max {
		return nil, ErrBounds
	}
	d := decoder{data: data, max: max}
	v, err := d.value(0)
	if err != nil {
		return nil, err
	}
	if d.pos != len(data) {
		return nil, ErrNonCanonical
	}
	return v, nil
}

// DecodeMap decodes a deterministic CBOR text-keyed map.
func DecodeMap(data []byte) (map[string]any, error) {
	v, err := Decode(data)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, ErrUnsupported
	}
	return m, nil
}
