package gguf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

// ---- synthetic GGUF builder ------------------------------------------------

type kv struct {
	key string
	raw func(b *bytes.Buffer) // writes type + value
}

type tdef struct {
	name   string
	dims   []uint64
	typ    uint32
	offset *uint64 // override the computed offset
}

type spec struct {
	version      uint32
	nTensorsLie  *uint64
	kvs          []kv
	tensors      []tdef
	align        uint64 // used for layout only; add a general.alignment kv to declare it
	trailing     []byte
	truncateTo   int
	noLastPad    bool
	headerPadBug int // shift data start by this many bytes
}

func w32(b *bytes.Buffer, v uint32)  { binary.Write(b, binary.LittleEndian, v) }
func w64(b *bytes.Buffer, v uint64)  { binary.Write(b, binary.LittleEndian, v) }
func wstr(b *bytes.Buffer, s string) { w64(b, uint64(len(s))); b.WriteString(s) }

func kvStr(k, v string) kv {
	return kv{k, func(b *bytes.Buffer) { w32(b, tString); wstr(b, v) }}
}
func kvU32(k string, v uint32) kv { return kv{k, func(b *bytes.Buffer) { w32(b, tUint32); w32(b, v) }} }
func kvStrArr(k string, n int) kv {
	return kv{k, func(b *bytes.Buffer) {
		w32(b, tArray)
		w32(b, tString)
		w64(b, uint64(n))
		for i := 0; i < n; i++ {
			wstr(b, fmt.Sprintf("tok%d", i))
		}
	}}
}

func tensorBytes(t tdef) uint64 {
	// Test helper: hostile shapes (unknown type, overflowing dims) just get
	// no data written; the validator must reject them from the header alone.
	gt, ok := ggmlTypes[t.typ]
	if !ok {
		return 0
	}
	n := uint64(1)
	for _, d := range t.dims {
		hi, lo := bits.Mul64(n, d)
		if hi != 0 || lo > 1<<24 {
			return 0
		}
		n = lo
	}
	return n / gt.BlockSize * gt.TypeSize
}

func pad(x, a uint64) uint64 { y, _ := padTo(x, a); return y }

func build(s spec) []byte {
	if s.version == 0 {
		s.version = 3
	}
	if s.align == 0 {
		s.align = DefaultAlign
	}
	var b bytes.Buffer
	w32(&b, ggufMagic)
	w32(&b, s.version)
	nt := uint64(len(s.tensors))
	if s.nTensorsLie != nil {
		nt = *s.nTensorsLie
	}
	w64(&b, nt)
	w64(&b, uint64(len(s.kvs)))
	for _, k := range s.kvs {
		wstr(&b, k.key)
		k.raw(&b)
	}
	off := uint64(0)
	offs := make([]uint64, len(s.tensors))
	for i, t := range s.tensors {
		offs[i] = off
		if t.offset != nil {
			offs[i] = *t.offset
		}
		wstr(&b, t.name)
		w32(&b, uint32(len(t.dims)))
		for _, d := range t.dims {
			w64(&b, d)
		}
		w32(&b, t.typ)
		w64(&b, offs[i])
		off = pad(off+tensorBytes(t), s.align)
	}
	if len(s.tensors) > 0 {
		for uint64(b.Len()) < pad(uint64(b.Len()), s.align) {
			b.WriteByte(0)
		}
		for i := 0; i < s.headerPadBug; i++ {
			b.WriteByte(0)
		}
		dataStart := uint64(b.Len())
		rng := rand.New(rand.NewSource(1))
		// Data is always written back to back. Offset overrides only change
		// the header, which is all the validator needs to reject them. (An
		// earlier version padded the data out to overridden offsets, which for
		// the "offset past eof" case meant writing ~1 TB of zeros.)
		for i, t := range s.tensors {
			_ = offs[i]
			data := make([]byte, tensorBytes(t))
			rng.Read(data)
			b.Write(data)
			last := i == len(s.tensors)-1
			if !(last && s.noLastPad) {
				for uint64(b.Len()-int(dataStart)) < pad(uint64(b.Len())-dataStart, s.align) {
					b.WriteByte(0)
				}
			}
		}
	}
	b.Write(s.trailing)
	out := b.Bytes()
	if s.truncateTo > 0 && s.truncateTo < len(out) {
		out = out[:s.truncateTo]
	}
	return out
}

// A small llama-like model: embeddings, 4 layers, head.
func llamaLike() spec {
	s := spec{kvs: []kv{kvStr("general.architecture", "llama"), kvStrArr("tokenizer.ggml.tokens", 100)}}
	s.tensors = append(s.tensors, tdef{name: "token_embd.weight", dims: []uint64{256, 100}, typ: 1})
	for l := 0; l < 4; l++ {
		for _, n := range []string{"attn_norm.weight", "attn_q.weight", "attn_k.weight", "ffn_up.weight"} {
			d := []uint64{256, 64}
			typ := uint32(12) // Q4_K
			if strings.HasSuffix(n, "norm.weight") {
				d, typ = []uint64{256}, 0
			}
			s.tensors = append(s.tensors, tdef{name: fmt.Sprintf("blk.%d.%s", l, n), dims: d, typ: typ})
		}
	}
	s.tensors = append(s.tensors,
		tdef{name: "output_norm.weight", dims: []uint64{256}, typ: 0},
		tdef{name: "output.weight", dims: []uint64{256, 100}, typ: 8})
	return s
}

func parseBytes(b []byte) (*File, error) { return Parse(bytes.NewReader(b), uint64(len(b))) }

// ---- valid files -----------------------------------------------------------

func TestValidLlamaLike(t *testing.T) {
	b := build(llamaLike())
	f, err := parseBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	if f.Architecture != "llama" || len(f.Tensors) != 19 {
		t.Fatalf("got arch %q, %d tensors", f.Architecture, len(f.Tensors))
	}
	tiles := Cut(f)
	want := []string{"header", "embed", "layer/0", "layer/1", "layer/2", "layer/3", "head"}
	if len(tiles) != len(want) {
		t.Fatalf("got %d tiles: %+v", len(tiles), tiles)
	}
	for i, r := range want {
		if tiles[i].Role != r {
			t.Errorf("tile %d role %q, want %q", i, tiles[i].Role, r)
		}
	}
	checkCover(t, tiles, uint64(len(b)))
}

func TestVocabOnlyFile(t *testing.T) {
	b := build(spec{kvs: []kv{kvStr("general.architecture", "llama"), kvStrArr("tokenizer.ggml.tokens", 10)}})
	f, err := parseBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	tiles := Cut(f)
	if len(tiles) != 1 || tiles[0].Length != uint64(len(b)) {
		t.Fatalf("vocab-only file should be one header tile, got %+v", tiles)
	}
}

func TestLastTensorUnpadded(t *testing.T) {
	s := llamaLike()
	s.noLastPad = true
	s.tensors[len(s.tensors)-1].dims = []uint64{32, 3} // 3 Q8_0 blocks = 102 bytes, not a multiple of 32
	if _, err := parseBytes(build(s)); err != nil {
		t.Fatal(err)
	}
}

func TestNonContiguousLayerGetsNumberedRuns(t *testing.T) {
	s := llamaLike()
	// Move blk.1.ffn_up after blk.2.* so layer 1 appears in two runs.
	var moved tdef
	var rest []tdef
	for _, t := range s.tensors {
		if t.name == "blk.1.ffn_up.weight" {
			moved = t
			continue
		}
		rest = append(rest, t)
		if t.name == "blk.2.ffn_up.weight" {
			rest = append(rest, moved)
		}
	}
	s.tensors = rest
	b := build(s)
	f, err := parseBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	tiles := Cut(f)
	var roles []string
	for _, t := range tiles {
		roles = append(roles, t.Role)
	}
	got := strings.Join(roles, ",")
	want := "header,embed,layer/0,layer/1/0,layer/2,layer/1/1,layer/3,head"
	if got != want {
		t.Fatalf("roles %s\nwant  %s", got, want)
	}
	if Summarise(tiles).SplitRoles != 1 {
		t.Fatal("expected one split role")
	}
	checkCover(t, tiles, uint64(len(b)))
}

func TestMoERoles(t *testing.T) {
	s := spec{kvs: []kv{kvStr("general.architecture", "qwen3moe")}}
	s.tensors = []tdef{
		{name: "blk.0.attn_q.weight", dims: []uint64{256, 8}, typ: 8},
		{name: "blk.0.ffn_gate_exps.weight", dims: []uint64{256, 8, 4}, typ: 8},
		{name: "blk.0.ffn_down_exps.weight", dims: []uint64{256, 8, 4}, typ: 8},
	}
	f, err := parseBytes(build(s))
	if err != nil {
		t.Fatal(err)
	}
	tiles := Cut(f)
	if tiles[1].Role != "layer/0" || tiles[2].Role != "experts/0" || len(tiles) != 3 {
		t.Fatalf("got %+v", tiles)
	}
}

func TestNonContiguousExpertRunsStayUngrouped(t *testing.T) {
	s := spec{kvs: []kv{kvStr("general.architecture", "gemma4")}}
	s.tensors = []tdef{
		{name: "blk.0.ffn_gate_exps.weight", dims: []uint64{256, 8, 4}, typ: 8},
		{name: "blk.0.attn_q.weight", dims: []uint64{256, 8}, typ: 8},
		{name: "blk.0.ffn_down_exps.weight", dims: []uint64{256, 8, 4}, typ: 8},
	}
	b := build(s)
	f, err := parseBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	tiles := Cut(f)
	got := ""
	for i, tile := range tiles {
		if i > 0 {
			got += ","
		}
		got += tile.Role
	}
	want := "header,experts/0/r0,layer/0,experts/0/r1"
	if got != want {
		t.Fatalf("roles = %s, want %s", got, want)
	}
	sum, err := Hash(bytes.NewReader(b), tiles)
	if err != nil {
		t.Fatal(err)
	}
	m, err := BuildManifest(f, sum, tiles, ManifestOptions{
		ModelID: "test/gemma4moe", Family: "Gemma4", VariantName: "Q4_0", QualitySuite: "qm-eval-0",
		FileName: "gemma4.gguf", Sources: []string{"https://huggingface.co/test/gemma4/resolve/abc/gemma4.gguf"},
		LicenseSPDX: "Apache-2.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.Experts != nil {
		t.Fatalf("unexpected grouped experts metadata: %+v", m.Experts)
	}
}

func TestMoEExpertGrouping(t *testing.T) {
	s := spec{kvs: []kv{kvStr("general.architecture", "qwen3moe")}}
	exps := []string{"ffn_gate_exps", "ffn_up_exps", "ffn_down_exps", "ffn_more_exps", "ffn_last_exps"}
	s.tensors = append(s.tensors, tdef{name: "blk.0.attn_q.weight", dims: []uint64{256, 8}, typ: 8})
	for _, n := range exps {
		s.tensors = append(s.tensors, tdef{name: "blk.0." + n + ".weight", dims: []uint64{256, 8, 4}, typ: 8})
	}
	s.tensors = append(s.tensors, tdef{name: "blk.1.attn_q.weight", dims: []uint64{256, 8}, typ: 8})
	for _, n := range exps[:3] {
		s.tensors = append(s.tensors, tdef{name: "blk.1." + n + ".weight", dims: []uint64{256, 8, 4}, typ: 8})
	}
	b := build(s)
	f, err := parseBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	roles := func(tiles []Tile) string {
		out := make([]string, len(tiles))
		for i, tl := range tiles {
			out[i] = tl.Role
		}
		return strings.Join(out, ",")
	}
	if got, want := roles(Cut(f)), "header,layer/0,experts/0,layer/1,experts/1"; got != want {
		t.Fatalf("default roles = %s, want %s", got, want)
	}
	grouped := CutWithOptions(f, CutOptions{ExpertGroupSize: 2})
	want := "header,layer/0,experts/0/0,experts/0/1,experts/0/2,layer/1,experts/1/0,experts/1/1"
	if got := roles(grouped); got != want {
		t.Fatalf("grouped roles = %s, want %s", got, want)
	}
	checkCover(t, grouped, uint64(len(b)))
	perTensor := CutWithOptions(f, CutOptions{ExpertGroupSize: 1})
	if got, want := roles(perTensor), "header,layer/0,experts/0/0,experts/0/1,experts/0/2,experts/0/3,experts/0/4,layer/1,experts/1/0,experts/1/1,experts/1/2"; got != want {
		t.Fatalf("per-tensor roles = %s, want %s", got, want)
	}
	checkCover(t, perTensor, uint64(len(b)))
	wide := CutWithOptions(f, CutOptions{ExpertGroupSize: 10})
	if got, want := roles(wide), "header,layer/0,experts/0/0,layer/1,experts/1/0"; got != want {
		t.Fatalf("wide-group roles = %s, want %s", got, want)
	}
	checkCover(t, wide, uint64(len(b)))
}

func checkCover(t *testing.T, tiles []Tile, size uint64) {
	t.Helper()
	pos := uint64(0)
	for _, tl := range tiles {
		if tl.Offset != pos || tl.Length == 0 {
			t.Fatalf("tile %q at %d len %d, expected start %d", tl.Role, tl.Offset, tl.Length, pos)
		}
		pos += tl.Length
	}
	if pos != size {
		t.Fatalf("tiles end at %d, file is %d", pos, size)
	}
}

// ---- determinism ------------------------------------------------------------

func u64p(v uint64) *uint64 { return &v }

// hostileCases is the S8 hostile GGUF set: every entry must be rejected
// as ErrInvalid. TestExportHostileSet writes it out for the sandboxed
// llama-server check (supervisor TestLinuxSandboxHostileGGUFs).
func hostileCases() map[string][]byte {
	base := llamaLike
	mod := func(f func(*spec)) []byte { s := base(); f(&s); return build(s) }
	patch := func(b []byte, at int, v []byte) []byte { c := append([]byte(nil), b...); copy(c[at:], v); return c }
	le64 := func(v uint64) []byte { b := make([]byte, 8); binary.LittleEndian.PutUint64(b, v); return b }
	good := build(base())

	cases := map[string][]byte{
		"empty file":         {},
		"bad magic":          patch(good, 0, []byte("GGUX")),
		"version 1":          mod(func(s *spec) { s.version = 1 }),
		"version 4":          mod(func(s *spec) { s.version = 4 }),
		"huge tensor count":  patch(good, 8, le64(1<<40)),
		"huge kv count":      patch(good, 16, le64(1<<40)),
		"lying tensor count": mod(func(s *spec) { s.nTensorsLie = u64p(50) }),
		"truncated header":   mod(func(s *spec) { s.truncateTo = 60 }),
		"truncated data":     mod(func(s *spec) { s.truncateTo = len(good) - 40 }),
		"trailing junk":      mod(func(s *spec) { s.trailing = bytes.Repeat([]byte{7}, 64) }),
		"huge key length":    patch(good, 24, le64(1<<50)),
		"empty key":          mod(func(s *spec) { s.kvs = append(s.kvs, kvStr("", "x")) }),
		"duplicate key":      mod(func(s *spec) { s.kvs = append(s.kvs, kvStr("general.architecture", "x")) }),
		"invalid utf8 key":   mod(func(s *spec) { s.kvs = append(s.kvs, kvStr("bad\xff", "x")) }),
		"unknown value type": mod(func(s *spec) { s.kvs = append(s.kvs, kv{"x", func(b *bytes.Buffer) { w32(b, 13) }}) }),
		"nested array": mod(func(s *spec) {
			s.kvs = append(s.kvs, kv{"x", func(b *bytes.Buffer) { w32(b, tArray); w32(b, tArray); w64(b, 1) }})
		}),
		"huge array": mod(func(s *spec) {
			s.kvs = append(s.kvs, kv{"x", func(b *bytes.Buffer) { w32(b, tArray); w32(b, tUint8); w64(b, 1<<40) }})
		}),
		"array past eof": mod(func(s *spec) {
			s.kvs = append(s.kvs, kv{"x", func(b *bytes.Buffer) { w32(b, tArray); w32(b, tUint64); w64(b, 1<<20) }})
		}),
		"bad bool":           mod(func(s *spec) { s.kvs = append(s.kvs, kv{"x", func(b *bytes.Buffer) { w32(b, tBool); b.WriteByte(2) }}) }),
		"alignment not pow2": mod(func(s *spec) { s.kvs = append(s.kvs, kvU32("general.alignment", 24)) }),
		"alignment zero":     mod(func(s *spec) { s.kvs = append(s.kvs, kvU32("general.alignment", 0)) }),
		"alignment wrong type": mod(func(s *spec) {
			s.kvs = append(s.kvs, kv{"general.alignment", func(b *bytes.Buffer) { w32(b, tUint64); w64(b, 32) }})
		}),
		"arch not string":     mod(func(s *spec) { s.kvs[0] = kvU32("general.architecture", 1) }),
		"empty tensor name":   mod(func(s *spec) { s.tensors[0].name = "" }),
		"long tensor name":    mod(func(s *spec) { s.tensors[0].name = strings.Repeat("a", 64) }),
		"duplicate tensor":    mod(func(s *spec) { s.tensors[2].name = s.tensors[1].name }),
		"zero dims":           mod(func(s *spec) { s.tensors[0].dims = nil }),
		"five dims":           mod(func(s *spec) { s.tensors[0].dims = []uint64{256, 1, 1, 1, 1} }),
		"zero dimension":      mod(func(s *spec) { s.tensors[0].dims = []uint64{256, 0} }),
		"element overflow":    mod(func(s *spec) { s.tensors[0].dims = []uint64{1 << 40, 1 << 40} }),
		"unknown ggml type":   mod(func(s *spec) { s.tensors[0].typ = 31 }),
		"row not block mult":  mod(func(s *spec) { s.tensors[1].dims = []uint64{255}; s.tensors[1].typ = 12 }),
		"misaligned offset":   mod(func(s *spec) { s.tensors[1].offset = u64p(4) }),
		"overlapping tensors": mod(func(s *spec) { s.tensors[2].offset = u64p(0) }),
		"offset past eof":     mod(func(s *spec) { s.tensors[len(s.tensors)-1].offset = u64p(1 << 40) }),
		"gap between tensors": mod(func(s *spec) { o := pad(tensorBytes(s.tensors[0]), 32) + 64; s.tensors[1].offset = u64p(o) }),
		"data start shifted":  mod(func(s *spec) { s.headerPadBug = 8 }),
	}
	return cases
}

func TestHostile(t *testing.T) {
	for name, b := range hostileCases() {
		t.Run(name, func(t *testing.T) {
			_, err := parseBytes(b)
			if err == nil {
				t.Fatal("accepted a hostile file")
			}
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("rejected, but not as ErrInvalid: %v", err)
			}
		})
	}
}

// ---- fuzzing ---------------------------------------------------------------

func FuzzParse(f *testing.F) {
	f.Add(build(llamaLike()))
	f.Add(build(spec{kvs: []kv{kvStr("general.architecture", "llama")}}))
	s := llamaLike()
	s.kvs = append(s.kvs, kvU32("general.alignment", 64))
	s.align = 64
	f.Add(build(s))
	f.Fuzz(func(t *testing.T, b []byte) {
		file, err := parseBytes(b)
		if err != nil {
			return
		}
		// Anything accepted must tile into exact, in-bounds coverage.
		pos := uint64(0)
		for _, tl := range Cut(file) {
			if tl.Offset != pos {
				t.Fatalf("gap/overlap at %d", pos)
			}
			pos += tl.Length
		}
		if pos != uint64(len(b)) {
			t.Fatalf("tiles end at %d, file is %d", pos, len(b))
		}
		for _, tn := range file.Tensors {
			if file.DataStart+tn.Offset+tn.Bytes > uint64(len(b)) {
				t.Fatalf("tensor %q outside file", tn.Name)
			}
		}
	})
}

func TestBigTileSplitIntoParts(t *testing.T) {
	tl := split(Tile{Role: "other/0", Offset: 1000, Length: 300 << 20})
	if len(tl) != 3 || tl[0].Role != "other/0/p0" || tl[2].Length != 300<<20-2*PartBytes {
		t.Fatalf("got %+v", tl)
	}
	pos := uint64(1000)
	for _, x := range tl {
		if x.Offset != pos {
			t.Fatalf("gap at %d", pos)
		}
		pos += x.Length
	}
	if s := Summarise(append([]Tile{{Role: "header", Length: 1}}, tl...)); s.SplitRoles != 0 {
		t.Fatal("parts must not count as a non-contiguous role")
	}
}

func TestBuildManifestFromTiles(t *testing.T) {
	b := build(llamaLike())
	f, err := parseBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	tiles := Cut(f)
	sum, err := Hash(bytes.NewReader(b), tiles)
	if err != nil {
		t.Fatal(err)
	}
	base := "man:" + strings.Repeat("b", 64)
	m, err := BuildManifest(f, sum, tiles, ManifestOptions{
		ModelID:       "test/llama-small",
		Family:        "Llama",
		Arch:          "", // inferred from GGUF general.architecture
		Params:        1234,
		ContextMax:    2048,
		VariantName:   "Q8_0",
		QualitySuite:  "qm-eval-0",
		FileName:      "llama-small.gguf",
		Sources:       []string{"https://huggingface.co/test/llama-small/resolve/abc/llama-small.gguf"},
		LicenseSPDX:   "MIT",
		Redistribute:  true,
		ContentLabels: []string{"general"},
		Trackers:      []string{"https://tracker.example/v0/"},
		Base:          &base,
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.Model.Arch != "llama" || m.Model.ID != "test/llama-small" || len(m.Files) != 1 || m.Files[0].Size != uint64(len(b)) ||
		m.Files[0].SHA256 != sum || m.License.SPDX != "MIT" || !m.License.Redistribute || m.Tiler != TilerVersion ||
		len(m.Tiles) != len(tiles) || m.Base == nil || *m.Base != base {
		t.Fatalf("unexpected manifest: %+v", m)
	}
	if err := manifest.Validate(m); err != nil {
		t.Fatal(err)
	}
}

func TestBuildManifestExpertGrouping(t *testing.T) {
	s := spec{kvs: []kv{kvStr("general.architecture", "qwen3moe")}}
	s.tensors = []tdef{
		{name: "blk.0.attn_q.weight", dims: []uint64{256, 8}, typ: 8},
		{name: "blk.0.ffn_gate_exps.weight", dims: []uint64{256, 8, 4}, typ: 8},
		{name: "blk.0.ffn_down_exps.weight", dims: []uint64{256, 8, 4}, typ: 8},
	}
	b := build(s)
	f, err := parseBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	opts := ManifestOptions{
		ModelID: "test/moe", Family: "Qwen3MoE", VariantName: "Q8_0", QualitySuite: "qm-eval-0",
		FileName: "moe.gguf", Sources: []string{"https://huggingface.co/test/moe/resolve/abc/moe.gguf"},
		LicenseSPDX: "Apache-2.0", Experts: &manifest.ExpertSpec{GroupSize: 2},
	}
	grouped := CutWithOptions(f, CutOptions{ExpertGroupSize: 2})
	sum, err := Hash(bytes.NewReader(b), grouped)
	if err != nil {
		t.Fatal(err)
	}
	m, err := BuildManifest(f, sum, grouped, opts)
	if err != nil {
		t.Fatal(err)
	}
	if m.Experts == nil || m.Experts.GroupSize != 2 || m.Tiler != TilerVersion || len(m.Tiles) != 3 || m.Tiles[2].Role != "experts/0/0" {
		t.Fatalf("grouped manifest = %+v", m)
	}
	if err := manifest.Validate(m); err != nil {
		t.Fatal(err)
	}
	// Mismatched group metadata and tile roles must be rejected.
	if _, err := BuildManifest(f, sum, grouped, func() ManifestOptions {
		o := opts
		o.Experts = nil
		return o
	}()); err == nil {
		t.Fatal("accepted grouped expert tiles without experts.group_size")
	}
	plain := Cut(f)
	if _, err := Hash(bytes.NewReader(b), plain); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildManifest(f, sum, plain, opts); err == nil {
		t.Fatal("accepted experts.group_size with ungrouped expert tiles")
	}
}

func TestBuildManifestRejectsBadOptions(t *testing.T) {
	b := build(llamaLike())
	f, err := parseBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	tiles := Cut(f)
	// Unhashed tiles are rejected before manifest construction.
	if _, err := BuildManifest(f, strings.Repeat("a", 64), tiles, ManifestOptions{
		ModelID: "m", Family: "f", VariantName: "q", QualitySuite: "s",
		FileName: "f.gguf", Sources: []string{"https://huggingface.co/a/b"}, LicenseSPDX: "MIT",
	}); err == nil {
		t.Fatal("accepted unhashed tiles")
	}
	if _, err := Hash(bytes.NewReader(b), tiles); err != nil {
		t.Fatal(err)
	}
	base := ManifestOptions{
		ModelID: "m", Family: "f", VariantName: "q", QualitySuite: "s",
		FileName: "f.gguf", Sources: []string{"https://huggingface.co/a/b"}, LicenseSPDX: "MIT",
	}
	cases := map[string]func(*ManifestOptions){
		"no model id":  func(o *ManifestOptions) { o.ModelID = "" },
		"no file name": func(o *ManifestOptions) { o.FileName = "" },
		"http source":  func(o *ManifestOptions) { o.Sources = []string{"http://huggingface.co/a/b"} },
		"no source":    func(o *ManifestOptions) { o.Sources = nil },
		"no license":   func(o *ManifestOptions) { o.LicenseSPDX = "" },
		"no suite":     func(o *ManifestOptions) { o.QualitySuite = "" },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			o := base
			mut(&o)
			if _, err := BuildManifest(f, strings.Repeat("a", 64), tiles, o); err == nil {
				t.Fatal("accepted invalid manifest options")
			}
		})
	}
	if _, err := BuildManifest(f, "", tiles, base); err == nil {
		t.Fatal("accepted missing file sha")
	}
	// Content label defaults to general.
	m, err := BuildManifest(f, strings.Repeat("a", 64), tiles, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.ContentLabels) != 1 || m.ContentLabels[0] != "general" {
		t.Fatalf("default content labels = %v", m.ContentLabels)
	}
}

// TestExportHostileSet writes the hostile set to QM_HOSTILE_OUT (one
// <name>.gguf per case) so it can be fed to a real llama-server inside the
// governor sandbox. Skipped unless the variable is set.
func TestExportHostileSet(t *testing.T) {
	dir := os.Getenv("QM_HOSTILE_OUT")
	if dir == "" {
		t.Skip("QM_HOSTILE_OUT not set")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, b := range hostileCases() {
		fn := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".gguf")
		if err := os.WriteFile(fn, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("wrote %d hostile files to %s", len(hostileCases()), dir)
}

func TestParseKeepsTheBlockCountsOfTheArchitecture(t *testing.T) {
	str := func(b []byte, s string) []byte {
		return append(binary.LittleEndian.AppendUint64(b, uint64(len(s))), s...)
	}
	num := func(b []byte, key string, typ, v uint32) []byte {
		b = binary.LittleEndian.AppendUint32(str(b, key), typ)
		return binary.LittleEndian.AppendUint32(b, v)
	}
	b := binary.LittleEndian.AppendUint32([]byte("GGUF"), 3)
	b = binary.LittleEndian.AppendUint64(b, 0)  // tensors
	b = binary.LittleEndian.AppendUint64(b, 12) // keys
	b = num(b, "glm.nextn_predict_layers", tInt32, 1)
	b = num(b, "other.block_count", tUint32, 99)
	b = num(b, "glm.block_count", tUint32, 7)
	b = num(b, "other.hyper_connection.count", tUint32, 9)
	b = num(b, "glm.hyper_connection.count", tUint32, 4)
	b = num(b, "glm.context_length", tUint32, 32768)
	b = num(b, "glm.embedding_length", tUint32, 640)
	b = num(b, "glm.attention.head_count", tUint32, 10)
	b = num(b, "glm.attention.key_length", tUint32, 100)
	b = binary.LittleEndian.AppendUint32(str(b, "glm.attention.head_count_kv"), tArray) // given per layer
	b = binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint32(b, tInt32), 3)
	for _, n := range []uint32{2, 5, 0} {
		b = binary.LittleEndian.AppendUint32(b, n)
	}
	b = num(b, "other.attention.value_length", tUint32, 9)
	b = str(binary.LittleEndian.AppendUint32(str(b, keyArchitecture), tString), "glm")
	f, err := Parse(bytes.NewReader(b), uint64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	if f.BlockCount != 7 || f.NextNPredictLayers != 1 || f.ResidualStreams != 4 {
		t.Fatalf("block count %d, next-token layers %d, residual streams %d", f.BlockCount, f.NextNPredictLayers, f.ResidualStreams)
	}
	// 7 layers, 5 heads, keys of 100 and values of 640/10, 2 bytes each.
	if f.ContextLength != 32768 || f.ContextTokenBytes != 7*5*164*2 {
		t.Fatalf("context %d tokens of %d bytes", f.ContextLength, f.ContextTokenBytes)
	}
}
