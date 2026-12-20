// Package compression implements the bounded stage wire codecs declared by a
// signed pipeline descriptor (zstd and lz4 frame formats). Compress never
// expands a payload: when the compressed form is not smaller, it returns the
// original bytes with an empty codec so a sender can fall back to raw frames.
// Decompress enforces the exact expected uncompressed tensor size and bounds
// decoder memory/output so hostile compressed payloads fail closed.
package compression

import (
	"bytes"
	"errors"
	"io"
	"math"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"
)

var (
	ErrUnsupportedCodec = errors.New("compression: unsupported codec")
	ErrInvalidData      = errors.New("compression: invalid compressed data")
	ErrSizeMismatch     = errors.New("compression: decoded size mismatch")
)

// Normalize returns the canonical codec name ("" for none/empty, "zstd" or
// "lz4") and whether the codec is supported.
func Normalize(codec string) (string, bool) {
	switch strings.TrimSpace(codec) {
	case "", "none":
		return "", true
	case "zstd":
		return "zstd", true
	case "lz4":
		return "lz4", true
	default:
		return "", false
	}
}

// Compress compresses data with codec when the compressed form is strictly
// smaller. It returns used=="" and the original slice for none/fallback.
func Compress(codec string, data []byte) (wire []byte, used string, err error) {
	codec, ok := Normalize(codec)
	if !ok {
		return nil, "", ErrUnsupportedCodec
	}
	if codec == "" || len(data) == 0 {
		return data, "", nil
	}
	var compressed []byte
	switch codec {
	case "zstd":
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedFastest))
		if err != nil {
			return nil, "", ErrInvalidData
		}
		compressed = enc.EncodeAll(data, nil)
		enc.Close()
	case "lz4":
		var buf bytes.Buffer
		writer := lz4.NewWriter(&buf)
		if err := writer.Apply(lz4.CompressionLevelOption(lz4.Fast), lz4.ConcurrencyOption(1)); err != nil {
			return nil, "", ErrInvalidData
		}
		if _, err := writer.Write(data); err != nil {
			_ = writer.Close()
			return nil, "", ErrInvalidData
		}
		if err := writer.Close(); err != nil {
			return nil, "", ErrInvalidData
		}
		compressed = buf.Bytes()
	default:
		return nil, "", ErrUnsupportedCodec
	}
	if len(compressed) == 0 || len(compressed) >= len(data) {
		return data, "", nil
	}
	return compressed, codec, nil
}

// Decompress expands one compressed frame payload and requires exactly
// expected uncompressed bytes. Memory/output is bounded by expected.
func Decompress(codec string, data []byte, expected uint64) ([]byte, error) {
	codec, ok := Normalize(codec)
	if !ok {
		return nil, ErrUnsupportedCodec
	}
	if codec == "" || len(data) == 0 || expected == 0 || expected > uint64(math.MaxInt64-1) {
		return nil, ErrInvalidData
	}
	switch codec {
	case "zstd":
		window := expected
		if window < 1<<20 {
			window = 1 << 20
		}
		dec, err := zstd.NewReader(nil,
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderMaxMemory(expected),
			zstd.WithDecoderMaxWindow(window),
		)
		if err != nil {
			return nil, ErrInvalidData
		}
		defer dec.Close()
		out, err := dec.DecodeAll(data, nil)
		if err != nil {
			return nil, ErrInvalidData
		}
		if uint64(len(out)) != expected {
			return nil, ErrSizeMismatch
		}
		return out, nil
	case "lz4":
		reader := lz4.NewReader(bytes.NewReader(data))
		out, err := io.ReadAll(io.LimitReader(reader, int64(expected)+1))
		if err != nil {
			return nil, ErrInvalidData
		}
		if uint64(len(out)) != expected {
			return nil, ErrSizeMismatch
		}
		return out, nil
	default:
		return nil, ErrUnsupportedCodec
	}
}
