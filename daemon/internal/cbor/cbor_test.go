package cbor

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestEncodeDecodeCanonicalValues(t *testing.T) {
	vals := []any{
		uint64(0), uint64(23), uint64(24), uint64(255), uint64(256), uint64(65536), uint64(1 << 40),
		int64(-1), int64(-1000), "hello", "", []byte{1, 2, 3}, []byte{}, true, false, nil,
		[]any{uint64(1), "two", []byte{3}},
		map[string]any{"b": uint64(2), "a": "first", "longer-key": []byte{0xff}},
	}
	for _, v := range vals {
		raw, err := Encode(v)
		if err != nil {
			t.Fatalf("encode %#v: %v", v, err)
		}
		got, err := Decode(raw)
		if err != nil {
			t.Fatalf("decode %#v (%x): %v", v, raw, err)
		}
		again, err := Encode(got)
		if err != nil || !bytes.Equal(raw, again) {
			t.Fatalf("not canonical %#v: %x vs %x err=%v", v, raw, again, err)
		}
	}
	raw, err := Encode(map[string]any{"b": uint64(1), "a": uint64(2)})
	if err != nil {
		t.Fatal(err)
	}
	// Map keys sort by encoded bytes: "a" (0x61 0x61) before "b" (0x61 0x62).
	want := []byte{0xa2, 0x61, 'a', 0x02, 0x61, 'b', 0x01}
	if !bytes.Equal(raw, want) {
		t.Fatalf("canonical map = %x, want %x", raw, want)
	}
	if _, err := Encode(map[string]any{"x": 1.5}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("float error = %v", err)
	}
	if _, err := Encode(map[string]any{"x": int64(-3)}); err != nil {
		t.Fatalf("negative int encode: %v", err)
	}
}

func TestDecodeRejectsNonCanonicalAndMalformed(t *testing.T) {
	cases := map[string][]byte{
		"truncated":         {},
		"indefinite":        {0x9f},
		"tag":               {0xc0, 0x00},
		"float":             {0xfb, 0, 0, 0, 0, 0, 0, 0, 0},
		"non-minimal 24":    {0x18, 0x01},
		"non-minimal 256":   {0x19, 0x00, 0xff},
		"non-minimal 65536": {0x1a, 0x00, 0x00, 0xff, 0xff},
		"trailing":          {0x00, 0x00},
		"unsorted map":      {0xa2, 0x61, 'b', 0x01, 0x61, 'a', 0x02},
		"duplicate key":     {0xa2, 0x61, 'a', 0x01, 0x61, 'a', 0x02},
		"non-text key":      {0xa1, 0x01, 0x02},
		"invalid utf8":      {0x61, 0xff},
		"reserved ai":       {0x1c},
		"oversize len":      {0x5b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
	}
	for name, raw := range cases {
		if _, err := Decode(raw); err == nil {
			t.Fatalf("accepted %s: %x", name, raw)
		}
	}
	// Depth limit.
	deep := []byte{0x81}
	for i := 0; i < MaxDepth+2; i++ {
		deep = append([]byte{0x81}, deep...)
	}
	if _, err := Decode(deep); err == nil {
		t.Fatal("accepted nested arrays beyond depth limit")
	}
	// Item limit.
	if _, err := Decode([]byte{0x98, 0xff}); err == nil {
		t.Fatal("accepted malformed/oversize array")
	}
}

func TestMapHelpersAndLimits(t *testing.T) {
	raw, err := EncodeMap(map[string]any{"v": uint64(0), "t": "ping", "payload": []byte("secret-canary")})
	if err != nil {
		t.Fatal(err)
	}
	m, err := DecodeMap(raw)
	if err != nil || m["t"] != "ping" || len(m) != 3 {
		t.Fatalf("decode map = %#v err=%v", m, err)
	}
	if _, err := DecodeMap([]byte{0x01}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("non-map decode error = %v", err)
	}
	if _, err := DecodeLimit(raw, 4); !errors.Is(err, ErrBounds) {
		t.Fatalf("limit error = %v", err)
	}
	if _, err := Decode([]byte(strings.Repeat("a", 100))); err == nil {
		t.Fatal("accepted malformed long data")
	}
}
