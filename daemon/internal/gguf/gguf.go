// Package gguf implements the strict GGUF validator and deterministic
// tiler rules from SPEC §2.1 and §5 step 10.
package gguf

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"strings"
	"unicode/utf8"
)

// Limits. Tighter than llama.cpp's own loader (1 GiB strings/arrays) on
// purpose: real files are far below these, hostile files are not.
const (
	MaxHeaderBytes  = 256 << 20 // tokenizer arrays make headers a few MB to tens of MB
	MaxKVs          = 1 << 16
	MaxTensors      = 1 << 16
	MaxStringLen    = 16 << 20 // chat templates are tens of KB
	MaxArrayLen     = 1 << 24
	MaxKeyLen       = 1 << 10
	MaxTensorName   = 63 // llama.cpp: name.length() < GGML_MAX_NAME (64)
	MaxDims         = 4  // GGML_MAX_DIMS
	MaxAlignment    = 1 << 20
	DefaultAlign    = 32
	ggufMagic       = 0x46554747 // "GGUF" little-endian
	keyAlignment    = "general.alignment"
	keyArchitecture = "general.architecture"
	// Keys under the architecture's own prefix that File keeps.
	keyBlockCount = ".block_count"
	keyNextN      = ".nextn_predict_layers"
	keyStreams    = ".hyper_connection.count"
	keyContext    = ".context_length"
	keyEmbedding  = ".embedding_length"
	keyHeads      = ".attention.head_count"
	keyHeadsKV    = ".attention.head_count_kv"
	keyKeyLen     = ".attention.key_length"
	keyValueLen   = ".attention.value_length"
	keyLoopStart  = ".loop.start"
	keyLoopEnd    = ".loop.end"
	keyLoopCount  = ".loop.count"
)

// GGUF metadata value types (gguf-py GGUFValueType).
const (
	tUint8 = iota
	tInt8
	tUint16
	tInt16
	tUint32
	tInt32
	tFloat32
	tBool
	tString
	tArray
	tUint64
	tInt64
	tFloat64
)

var fixedSize = map[uint32]uint64{
	tUint8: 1, tInt8: 1, tUint16: 2, tInt16: 2, tUint32: 4, tInt32: 4,
	tFloat32: 4, tBool: 1, tUint64: 8, tInt64: 8, tFloat64: 8,
}

// ggmlType is (block size in elements, bytes per block), copied from
// llama.cpp gguf-py GGML_QUANT_SIZES at commit b80ec40 (29 Nov 2026), plus
// PTQ1_0 from llama.cpp master (22 Dec 2026; cross-checked against
// block_ptq1_0 in ggml-common.h). Unknown types are rejected: when llama.cpp
// adds a type, this table must be updated deliberately. The ggml-types CI
// workflow (TestGGMLTypeTableMatchesGGUFPy) reports drift weekly.
type ggmlType struct {
	Name      string
	BlockSize uint64
	TypeSize  uint64
}

const qkK = 256

var ggmlTypes = map[uint32]ggmlType{
	0:  {"F32", 1, 4},
	1:  {"F16", 1, 2},
	2:  {"Q4_0", 32, 2 + 16},
	3:  {"Q4_1", 32, 2 + 2 + 16},
	6:  {"Q5_0", 32, 2 + 4 + 16},
	7:  {"Q5_1", 32, 2 + 2 + 4 + 16},
	8:  {"Q8_0", 32, 2 + 32},
	9:  {"Q8_1", 32, 2 + 2 + 32},
	10: {"Q2_K", 256, 2 + 2 + qkK/16 + qkK/4},
	11: {"Q3_K", 256, 2 + qkK/4 + qkK/8 + 12},
	12: {"Q4_K", 256, 2 + 2 + qkK/2 + 12},
	13: {"Q5_K", 256, 2 + 2 + qkK/2 + qkK/8 + 12},
	14: {"Q6_K", 256, 2 + qkK/2 + qkK/4 + qkK/16},
	15: {"Q8_K", 256, 4 + qkK + qkK/8},
	16: {"IQ2_XXS", 256, 2 + qkK/4},
	17: {"IQ2_XS", 256, 2 + qkK/4 + qkK/32},
	18: {"IQ3_XXS", 256, 2 + qkK/4 + qkK/8},
	19: {"IQ1_S", 256, 2 + qkK/8 + qkK/16},
	20: {"IQ4_NL", 32, 2 + 16},
	21: {"IQ3_S", 256, 2 + qkK/4 + qkK/8 + qkK/32 + 4},
	22: {"IQ2_S", 256, 2 + qkK/4 + qkK/16},
	23: {"IQ4_XS", 256, 2 + 2 + qkK/2 + qkK/64},
	24: {"I8", 1, 1},
	25: {"I16", 1, 2},
	26: {"I32", 1, 4},
	27: {"I64", 1, 8},
	28: {"F64", 1, 8},
	29: {"IQ1_M", 256, qkK/8 + qkK/16 + qkK/32},
	30: {"BF16", 1, 2},
	34: {"TQ1_0", 256, 2 + 4*13},
	35: {"TQ2_0", 256, 2 + 64},
	39: {"MXFP4", 32, 1 + 16},
	40: {"NVFP4", 64, 4 + 32},
	41: {"Q1_0", 128, 2 + 16},
	42: {"Q2_0", 64, 2 + 16},
	43: {"F8_E4M3", 1, 1},
	// Ternary, one scale per 128 weights: qs (128-8)/5 + qh 128/64 + f16 d.
	143: {"PTQ1_0", 128, (128-4*128/64)/5 + 128/64 + 2},
}

// Tensor is one validated tensor-info entry.
type Tensor struct {
	Name   string
	Dims   []uint64
	Type   uint32
	Offset uint64 // relative to DataStart
	Bytes  uint64 // exact size, without padding
}

// File is a validated GGUF header.
type File struct {
	Version      uint32
	Alignment    uint64
	Architecture string
	KeyCount     int
	// BlockCount and NextNPredictLayers are the architecture's block_count and
	// nextn_predict_layers, 0 if absent.
	BlockCount         uint64
	NextNPredictLayers uint64
	// ResidualStreams is the architecture's hyper_connection.count: how many
	// parallel hidden states its layers pass on for each token, 0 if absent.
	ResidualStreams uint64
	// ContextLength is the longest context the model was made for, in tokens,
	// 0 if absent.
	ContextLength uint64
	// ContextTokenBytes is the most memory one token of context takes at 16
	// bits a value, 0 if the header does not say. Models whose layers do not
	// all keep the whole context need less.
	ContextTokenBytes uint64
	// LoopStart, LoopEnd and LoopCount describe a looped core: the stored
	// blocks [LoopStart, LoopEnd) execute LoopCount times with a separate cache
	// slot per visit. Zero when the model does not declare a loop.
	LoopStart, LoopEnd, LoopCount uint64
	Tensors                       []Tensor
	DataStart                     uint64 // absolute offset of the tensor-data section
	DataEnd                       uint64 // absolute end of the last tensor (unpadded)
	Size                          uint64 // file size
}

// ErrInvalid wraps every rejection so callers can tell "bad file" from I/O errors.
var ErrInvalid = errors.New("invalid gguf")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

type reader struct {
	br   *bufio.Reader
	pos  uint64
	size uint64
}

func (r *reader) need(n uint64) error {
	if n > r.size-r.pos {
		return invalid("truncated: need %d bytes at offset %d, file is %d bytes", n, r.pos, r.size)
	}
	if r.pos+n > MaxHeaderBytes {
		return invalid("header larger than %d bytes", MaxHeaderBytes)
	}
	return nil
}

func (r *reader) bytes(n uint64) ([]byte, error) {
	if err := r.need(n); err != nil {
		return nil, err
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r.br, b); err != nil {
		return nil, err
	}
	r.pos += n
	return b, nil
}

func (r *reader) skip(n uint64) error {
	if err := r.need(n); err != nil {
		return err
	}
	if _, err := r.br.Discard(int(n)); err != nil {
		return err
	}
	r.pos += n
	return nil
}

func (r *reader) u32() (uint32, error) {
	b, err := r.bytes(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

func (r *reader) u64() (uint64, error) {
	b, err := r.bytes(8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b), nil
}

func (r *reader) str(max uint64, what string) (string, error) {
	n, err := r.u64()
	if err != nil {
		return "", err
	}
	if n > max {
		return "", invalid("%s length %d exceeds limit %d", what, n, max)
	}
	b, err := r.bytes(n)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(b) {
		return "", invalid("%s is not valid UTF-8", what)
	}
	return string(b), nil
}

// skipValue validates and skips one metadata value of type t.
// Arrays of arrays are rejected, as llama.cpp does.
func (r *reader) skipValue(t uint32, key string, inArray bool) error {
	if sz, ok := fixedSize[t]; ok {
		if t == tBool {
			b, err := r.bytes(1)
			if err != nil {
				return err
			}
			if b[0] > 1 {
				return invalid("key %q: bool value %d", key, b[0])
			}
			return nil
		}
		return r.skip(sz)
	}
	switch t {
	case tString:
		_, err := r.str(MaxStringLen, "string value of "+key)
		return err
	case tArray:
		if inArray {
			return invalid("key %q: nested arrays are not allowed", key)
		}
		et, err := r.u32()
		if err != nil {
			return err
		}
		n, err := r.u64()
		if err != nil {
			return err
		}
		if n > MaxArrayLen {
			return invalid("key %q: array length %d exceeds limit %d", key, n, MaxArrayLen)
		}
		if et == tArray {
			return invalid("key %q: nested arrays are not allowed", key)
		}
		if sz, ok := fixedSize[et]; ok && et != tBool {
			hi, lo := bits.Mul64(n, sz)
			if hi != 0 {
				return invalid("key %q: array byte size overflows", key)
			}
			return r.skip(lo)
		}
		if et != tString && et != tBool {
			return invalid("key %q: unknown array element type %d", key, et)
		}
		for i := uint64(0); i < n; i++ {
			if err := r.skipValue(et, key, true); err != nil {
				return err
			}
		}
		return nil
	default:
		return invalid("key %q: unknown value type %d", key, t)
	}
}

// count is skipValue for a value that may be a count: it also returns a
// non-negative integer's value.
func (r *reader) count(t uint32, key string) (n uint64, ok bool, err error) {
	switch t {
	case tUint8, tInt8, tUint16, tInt16, tUint32, tInt32, tUint64, tInt64:
	default:
		return 0, false, r.skipValue(t, key, false)
	}
	b, err := r.bytes(fixedSize[t])
	if err != nil {
		return 0, false, err
	}
	var full [8]byte
	copy(full[:], b)
	signed := t == tInt8 || t == tInt16 || t == tInt32 || t == tInt64
	if signed && b[len(b)-1]&0x80 != 0 {
		return 0, false, nil
	}
	return binary.LittleEndian.Uint64(full[:]), true, nil
}

// maxCount is count that also takes an array, for a value given per layer, and
// returns its largest count.
func (r *reader) maxCount(t uint32, key string) (n uint64, ok bool, err error) {
	if t != tArray {
		return r.count(t, key)
	}
	et, err := r.u32()
	if err != nil {
		return 0, false, err
	}
	length, err := r.u64()
	if err != nil {
		return 0, false, err
	}
	if length > MaxArrayLen {
		return 0, false, invalid("key %q: array length %d exceeds limit %d", key, length, MaxArrayLen)
	}
	if et == tArray {
		return 0, false, invalid("key %q: nested arrays are not allowed", key)
	}
	ok = length > 0
	for range length {
		v, isCount, err := r.count(et, key)
		if err != nil {
			return 0, false, err
		}
		n, ok = max(n, v), ok && isCount
	}
	return n, ok, nil
}

func keptCount(key string) bool {
	for _, suffix := range []string{keyBlockCount, keyNextN, keyStreams, keyContext, keyEmbedding, keyHeads, keyHeadsKV, keyKeyLen, keyValueLen, keyLoopStart, keyLoopEnd, keyLoopCount} {
		if strings.HasSuffix(key, suffix) {
			return true
		}
	}
	return false
}

// contextTokenBytes works out File.ContextTokenBytes, with llama.cpp's
// defaults for absent keys.
func contextTokenBytes(arch string, counts map[string]uint64) uint64 {
	heads := counts[arch+keyHeads]
	kvHeads, ok := counts[arch+keyHeadsKV]
	if !ok {
		kvHeads = heads
	}
	length := func(key string) uint64 {
		if n, ok := counts[arch+key]; ok || heads == 0 {
			return n
		}
		return counts[arch+keyEmbedding] / heads
	}
	layers, k, v := counts[arch+keyBlockCount], length(keyKeyLen), length(keyValueLen)
	if max(layers, kvHeads, k, v) > 1<<14 || k == 0 || v == 0 {
		return 0
	}
	return layers * kvHeads * (k + v) * 2
}

func padTo(x, align uint64) (uint64, bool) {
	rem := x % align
	if rem == 0 {
		return x, true
	}
	add := align - rem
	if x > ^uint64(0)-add {
		return 0, false
	}
	return x + add, true
}

// Parse reads and strictly validates a GGUF header from r (size bytes long).
// It never trusts a count or length before checking it against the bytes
// actually left in the file, so hostile headers cannot force big allocations.
func Parse(ra io.ReaderAt, size uint64) (*File, error) {
	r := &reader{br: bufio.NewReaderSize(io.NewSectionReader(ra, 0, int64(size)), 1<<16), size: size}
	f := &File{Size: size, Alignment: DefaultAlign}

	magic, err := r.u32()
	if err != nil {
		return nil, err
	}
	if magic != ggufMagic {
		return nil, invalid("bad magic %#x", magic)
	}
	if f.Version, err = r.u32(); err != nil {
		return nil, err
	}
	if f.Version != 2 && f.Version != 3 {
		return nil, invalid("unsupported GGUF version %d (want 2 or 3)", f.Version)
	}
	nTensors, err := r.u64()
	if err != nil {
		return nil, err
	}
	nKV, err := r.u64()
	if err != nil {
		return nil, err
	}
	if nTensors > MaxTensors {
		return nil, invalid("tensor count %d exceeds limit %d", nTensors, MaxTensors)
	}
	if nKV > MaxKVs {
		return nil, invalid("metadata count %d exceeds limit %d", nKV, MaxKVs)
	}

	seen := make(map[string]bool)
	// The architecture may be declared after the keys under its prefix.
	counts := make(map[string]uint64)
	for i := uint64(0); i < nKV; i++ {
		key, err := r.str(MaxKeyLen, "key")
		if err != nil {
			return nil, err
		}
		if key == "" {
			return nil, invalid("metadata key %d is empty", i)
		}
		if seen[key] {
			return nil, invalid("duplicate metadata key %q", key)
		}
		seen[key] = true
		t, err := r.u32()
		if err != nil {
			return nil, err
		}
		switch key {
		case keyAlignment:
			if t != tUint32 {
				return nil, invalid("%s must be uint32, got type %d", keyAlignment, t)
			}
			a, err := r.u32()
			if err != nil {
				return nil, err
			}
			if a == 0 || a&(a-1) != 0 || a > MaxAlignment {
				return nil, invalid("alignment %d is not a power of two in [1, %d]", a, MaxAlignment)
			}
			f.Alignment = uint64(a)
		case keyArchitecture:
			if t != tString {
				return nil, invalid("%s must be a string, got type %d", keyArchitecture, t)
			}
			if f.Architecture, err = r.str(256, keyArchitecture); err != nil {
				return nil, err
			}
		default:
			if keptCount(key) {
				n, ok, err := r.maxCount(t, key)
				if err != nil {
					return nil, err
				}
				if ok {
					counts[key] = n
				}
			} else if err := r.skipValue(t, key, false); err != nil {
				return nil, err
			}
		}
	}
	f.KeyCount = int(nKV)
	f.BlockCount = counts[f.Architecture+keyBlockCount]
	f.NextNPredictLayers = counts[f.Architecture+keyNextN]
	f.ResidualStreams = counts[f.Architecture+keyStreams]
	f.ContextLength = counts[f.Architecture+keyContext]
	f.ContextTokenBytes = contextTokenBytes(f.Architecture, counts)
	f.LoopStart = counts[f.Architecture+keyLoopStart]
	f.LoopEnd = counts[f.Architecture+keyLoopEnd]
	f.LoopCount = counts[f.Architecture+keyLoopCount]

	names := make(map[string]bool)
	for i := uint64(0); i < nTensors; i++ {
		name, err := r.str(MaxTensorName, "tensor name")
		if err != nil {
			return nil, err
		}
		if name == "" {
			return nil, invalid("tensor %d has an empty name", i)
		}
		if names[name] {
			return nil, invalid("duplicate tensor name %q", name)
		}
		names[name] = true
		nd, err := r.u32()
		if err != nil {
			return nil, err
		}
		if nd < 1 || nd > MaxDims {
			return nil, invalid("tensor %q: %d dimensions, want 1..%d", name, nd, MaxDims)
		}
		dims := make([]uint64, nd)
		elems := uint64(1)
		for d := range dims {
			if dims[d], err = r.u64(); err != nil {
				return nil, err
			}
			if dims[d] == 0 || dims[d] > 1<<62 {
				return nil, invalid("tensor %q: dimension %d is %d", name, d, dims[d])
			}
			hi, lo := bits.Mul64(elems, dims[d])
			if hi != 0 || lo > 1<<62 {
				return nil, invalid("tensor %q: element count overflows", name)
			}
			elems = lo
		}
		typ, err := r.u32()
		if err != nil {
			return nil, err
		}
		gt, ok := ggmlTypes[typ]
		if !ok {
			return nil, invalid("tensor %q: unknown ggml type %d", name, typ)
		}
		if dims[0]%gt.BlockSize != 0 {
			return nil, invalid("tensor %q: row length %d not a multiple of %s block size %d", name, dims[0], gt.Name, gt.BlockSize)
		}
		hi, nbytes := bits.Mul64(elems/gt.BlockSize, gt.TypeSize)
		if hi != 0 || nbytes > 1<<62 {
			return nil, invalid("tensor %q: byte size overflows", name)
		}
		off, err := r.u64()
		if err != nil {
			return nil, err
		}
		f.Tensors = append(f.Tensors, Tensor{Name: name, Dims: dims, Type: typ, Offset: off, Bytes: nbytes})
	}

	headerEnd := r.pos
	if nTensors == 0 {
		// Vocab-only files: no data section. Anything after the header is junk.
		if headerEnd != size {
			return nil, invalid("%d unexpected bytes after header in a file with no tensors", size-headerEnd)
		}
		f.DataStart, f.DataEnd = headerEnd, headerEnd
		return f, nil
	}
	ds, ok := padTo(headerEnd, f.Alignment)
	if !ok || ds > size {
		return nil, invalid("data section start %d is past end of file (%d)", ds, size)
	}
	f.DataStart = ds

	// llama.cpp's own rule: tensors are laid out back to back in declaration
	// order, each padded to the alignment. Enforcing it rules out overlaps,
	// gaps, misalignment and out-of-order data in one check.
	expect := uint64(0)
	for i, t := range f.Tensors {
		if t.Offset != expect {
			return nil, invalid("tensor %q: offset %d, expected %d", t.Name, t.Offset, expect)
		}
		end := expect + t.Bytes
		if end < expect || end > size-ds {
			return nil, invalid("tensor %q: data [%d, %d) runs past end of file", t.Name, ds+expect, ds+end)
		}
		f.DataEnd = ds + end
		if i < len(f.Tensors)-1 {
			if expect, ok = padTo(end, f.Alignment); !ok {
				return nil, invalid("tensor %q: padded size overflows", t.Name)
			}
		}
	}
	// The last tensor may or may not be padded; nothing else may follow it.
	maxEnd, ok := padTo(f.DataEnd, f.Alignment)
	if !ok || size < f.DataEnd || size > maxEnd {
		return nil, invalid("file is %d bytes; data ends at %d (padded %d): trailing bytes", size, f.DataEnd, maxEnd)
	}
	return f, nil
}

// TypeName returns the ggml type name for a tensor type.
func TypeName(t uint32) string { return ggmlTypes[t].Name }
