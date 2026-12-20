package compression

import (
	"bytes"
	"errors"
	"math/rand"
	"testing"
)

func TestNormalizeCompressDecompressRoundTrip(t *testing.T) {
	for input, want := range map[string]string{"": "", "none": "", "zstd": "zstd", "lz4": "lz4", " zstd ": "zstd"} {
		got, ok := Normalize(input)
		if !ok || got != want {
			t.Fatalf("Normalize(%q) = %q ok=%v want %q", input, got, ok, want)
		}
	}
	for _, bad := range []string{"gzip", "zstd2", "nonee"} {
		if _, ok := Normalize(bad); ok {
			t.Fatalf("accepted unsupported codec %q", bad)
		}
	}
	raw := bytes.Repeat([]byte("Quiltmesh stage hidden-state activation compression test payload. "), 4096)
	for _, codec := range []string{"zstd", "lz4"} {
		wire, used, err := Compress(codec, raw)
		if err != nil || used != codec || len(wire) >= len(raw) {
			t.Fatalf("%s compress used=%q wire=%d raw=%d err=%v", codec, used, len(wire), len(raw), err)
		}
		got, err := Decompress(codec, wire, uint64(len(raw)))
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("%s decompress len=%d err=%v", codec, len(got), err)
		}
		// Wrong exact expected size and corrupt/truncated data fail closed.
		if _, err := Decompress(codec, wire, uint64(len(raw)-1)); !errors.Is(err, ErrSizeMismatch) && !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s short expected error = %v", codec, err)
		}
		if _, err := Decompress(codec, wire, uint64(len(raw)+1)); !errors.Is(err, ErrSizeMismatch) && !errors.Is(err, ErrInvalidData) {
			t.Fatalf("%s long expected error = %v", codec, err)
		}
		corrupt := append([]byte(nil), wire...)
		corrupt[len(corrupt)/2] ^= 0xff
		if _, err := Decompress(codec, corrupt, uint64(len(raw))); err == nil {
			t.Fatalf("%s accepted corrupt payload", codec)
		}
		if _, err := Decompress(codec, wire[:len(wire)/2], uint64(len(raw))); err == nil {
			t.Fatalf("%s accepted truncated payload", codec)
		}
	}
	// Incompressible tiny payloads fall back to raw bytes/codec "".
	random := make([]byte, 64)
	_, _ = rand.New(rand.NewSource(7)).Read(random)
	for _, codec := range []string{"zstd", "lz4"} {
		wire, used, err := Compress(codec, random)
		if err != nil || (used != "" && used != codec) {
			t.Fatalf("%s random compress used=%q err=%v", codec, used, err)
		}
		if used == "" && !bytes.Equal(wire, random) {
			t.Fatalf("%s fallback changed bytes", codec)
		}
	}
	wire, used, err := Compress("none", raw)
	if err != nil || used != "" || !bytes.Equal(wire, raw) {
		t.Fatalf("none compress used=%q err=%v", used, err)
	}
	if _, _, err := Compress("gzip", raw); !errors.Is(err, ErrUnsupportedCodec) {
		t.Fatalf("bad codec compress error = %v", err)
	}
	if _, err := Decompress("", raw, uint64(len(raw))); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("empty codec decompress error = %v", err)
	}
	if _, err := Decompress("gzip", raw, uint64(len(raw))); !errors.Is(err, ErrUnsupportedCodec) {
		t.Fatalf("bad codec decompress error = %v", err)
	}
	if _, err := Decompress("zstd", raw, ^uint64(0)); !errors.Is(err, ErrInvalidData) {
		t.Fatalf("huge expected decompress error = %v", err)
	}
	// Decompression bombs beyond expected are rejected without trusting the
	// frame's declared size.
	big := bytes.Repeat([]byte("A"), 2<<20)
	compact, used, err := Compress("zstd", big)
	if err != nil || used != "zstd" {
		t.Fatalf("bomb compress used=%q err=%v", used, err)
	}
	if _, err := Decompress("zstd", compact, 1024); err == nil {
		t.Fatal("zstd accepted output beyond expected bound")
	}
	compactLZ4, used, err := Compress("lz4", big)
	if err != nil || used != "lz4" {
		t.Fatalf("lz4 bomb compress used=%q err=%v", used, err)
	}
	if _, err := Decompress("lz4", compactLZ4, 1024); err == nil {
		t.Fatal("lz4 accepted output beyond expected bound")
	}
}
