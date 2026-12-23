// Package slicetest builds a small layered GGUF model for slice tests.
package slicetest

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

const (
	typeUint32 = 4 // GGUF metadata value types
	typeString = 8
	typeF32    = 0 // ggml tensor type
)

// Model returns a single-file GGUF with token_embd.weight, blk.N.a and blk.N.b
// for each of the layers, and output_norm.weight, along with its manifest of
// cut and hashed tiles. The bytes are the same on every call. It panics if the
// fixture does not pass the GGUF and manifest validators.
func Model(layers int) (data []byte, m manifest.Manifest) {
	return ModelNextN(layers, 0)
}

// ModelNextN is Model with extra next-token prediction blocks after the
// layers, counted in block_count and named blk.N.nextn.a, as MTP models have.
func ModelNextN(layers, nextn int) (data []byte, m manifest.Manifest) {
	data = build(layers, nextn)
	f, err := gguf.Parse(bytes.NewReader(data), uint64(len(data)))
	if err != nil {
		panic(err)
	}
	tiles := gguf.Cut(f)
	sha, err := gguf.Hash(bytes.NewReader(data), tiles)
	if err != nil {
		panic(err)
	}
	built, err := gguf.BuildManifest(f, sha, tiles, gguf.ManifestOptions{
		ModelID:      "slicetest",
		VariantName:  "F32",
		QualitySuite: "none",
		FileName:     "slicetest.gguf",
		Sources:      []string{"https://example.invalid/slicetest.gguf"},
		LicenseSPDX:  "Apache-2.0",
	})
	if err != nil {
		panic(err)
	}
	return data, *built
}

func build(layers, nextn int) []byte {
	type tensor struct {
		name  string
		elems uint64
	}
	tensors := []tensor{{"token_embd.weight", 64}}
	for i := range layers {
		// 12 F32 values leave padding before the next tensor.
		tensors = append(tensors,
			tensor{fmt.Sprintf("blk.%d.a", i), 12},
			tensor{fmt.Sprintf("blk.%d.b", i), 24})
	}
	for i := layers; i < layers+nextn; i++ {
		tensors = append(tensors, tensor{fmt.Sprintf("blk.%d.nextn.a", i), 12})
	}
	tensors = append(tensors, tensor{"output_norm.weight", 16})

	var b bytes.Buffer
	put := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	str := func(s string) {
		put(uint64(len(s)))
		b.WriteString(s)
	}
	pad := func() {
		for b.Len()%gguf.DefaultAlign != 0 {
			b.WriteByte(0)
		}
	}

	b.WriteString("GGUF")
	put(uint32(3))
	put(uint64(len(tensors)))
	keys := uint64(2)
	if nextn > 0 {
		keys++
	}
	put(keys)
	// The counts come before the architecture: key order is free.
	str("llama.block_count")
	put(uint32(typeUint32))
	put(uint32(layers + nextn))
	if nextn > 0 {
		str("llama.nextn_predict_layers")
		put(uint32(typeUint32))
		put(uint32(nextn))
	}
	str("general.architecture")
	put(uint32(typeString))
	str("llama")

	var offset uint64
	for _, t := range tensors {
		str(t.name)
		put(uint32(1))
		put(t.elems)
		put(uint32(typeF32))
		put(offset)
		offset += (t.elems*4 + gguf.DefaultAlign - 1) / gguf.DefaultAlign * gguf.DefaultAlign
	}
	pad()

	// Distinct contents keep every tile ID distinct.
	random := rand.New(rand.NewSource(1))
	for _, t := range tensors {
		p := make([]byte, t.elems*4)
		random.Read(p)
		b.Write(p)
		pad()
	}
	return b.Bytes()
}
