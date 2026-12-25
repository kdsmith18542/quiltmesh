package tokenizer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

func wordPieceDoc(vocab map[string]uint64) map[string]any {
	special := func(name string) any { return map[string]any{"SpecialToken": map[string]any{"id": name, "type_id": 0}} }
	return map[string]any{
		"added_tokens": []any{
			map[string]any{"id": 1, "content": "[CLS]", "special": true},
			map[string]any{"id": 2, "content": "[SEP]", "special": true},
		},
		"normalizer": map[string]any{"type": "BertNormalizer", "clean_text": true,
			"handle_chinese_chars": true, "strip_accents": nil, "lowercase": true},
		"pre_tokenizer": map[string]any{"type": "BertPreTokenizer"},
		"post_processor": map[string]any{
			"type":   "TemplateProcessing",
			"single": []any{special("[CLS]"), map[string]any{"Sequence": map[string]any{"id": "A", "type_id": 0}}, special("[SEP]")},
			"special_tokens": map[string]any{
				"[CLS]": map[string]any{"id": "[CLS]", "ids": []int{1}},
				"[SEP]": map[string]any{"id": "[SEP]", "ids": []int{2}},
			},
		},
		"decoder": map[string]any{"type": "WordPiece", "prefix": "##"},
		"model": map[string]any{"type": "WordPiece", "unk_token": "[UNK]",
			"continuing_subword_prefix": "##", "max_input_chars_per_word": 100, "vocab": vocab},
	}
}

func parseDoc(t *testing.T, doc map[string]any) (*Tokenizer, error) {
	t.Helper()
	files := map[string][]byte{"tokenizer_config.json": []byte(`{"tokenizer_class":"BertTokenizer"}`)}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	files["tokenizer.json"] = raw
	spec := &manifest.TokenizerSpec{
		Format: manifest.TokenizerFormatHFBPE, TokenizerPath: "tokenizer.json",
		TemplatePath: "tokenizer_config.json", TemplateHash: manifest.TemplateHashForChatTemplate(""),
	}
	for name, b := range files {
		sum := sha256.Sum256(b)
		spec.Files = append(spec.Files, manifest.File{Path: name, Size: uint64(len(b)), SHA256: hex.EncodeToString(sum[:])})
	}
	return Parse(spec, files)
}

func TestWordPieceEncode(t *testing.T) {
	tok, err := parseDoc(t, wordPieceDoc(map[string]uint64{
		"[UNK]": 0, "[CLS]": 1, "[SEP]": 2, "embed": 3, "##ding": 4, "##s": 5, "cafe": 6,
		"!": 7, "don": 8, "'": 9, "t": 10, "中": 11, "文": 12, "$": 13,
	}))
	if err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string][]uint64{
		"Embeddings":               {1, 3, 4, 5, 2},
		"  CAFÉ!\n":                {1, 6, 7, 2},
		"don't":                    {1, 8, 9, 10, 2},
		"中文":                       {1, 11, 12, 2},
		"embed\u200b $":            {1, 3, 13, 2},
		"embedx cafe":              {1, 0, 6, 2},
		"embed\u0085ding\vs\tcafe": {1, 3, 4, 5, 6, 2},
		"embed\fding\u00a0cafe":    {1, 3, 4, 6, 2},
		strings.Repeat("s", 101):   {1, 0, 2},
		"":                         {1, 2},
	} {
		got, err := tok.Encode(text)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("Encode(%q) = %v %v, want %v", text, got, err, want)
		}
	}
	if _, err := tok.Decode([]uint64{3}); err == nil {
		t.Error("Decode should refuse an embedding tokenizer")
	}
}

func TestWordPieceRejectsWhatItCannotFollow(t *testing.T) {
	for _, field := range []string{"normalizer", "pre_tokenizer", "post_processor", "decoder"} {
		doc := wordPieceDoc(map[string]uint64{"[UNK]": 0, "[CLS]": 1, "[SEP]": 2})
		doc[field] = map[string]any{"type": "ByteLevel"}
		if _, err := parseDoc(t, doc); err == nil {
			t.Errorf("accepted an unknown %s", field)
		}
	}
	if _, err := parseDoc(t, wordPieceDoc(map[string]uint64{"[CLS]": 1, "[SEP]": 2})); err == nil {
		t.Error("accepted a vocabulary without the unknown token")
	}
}
