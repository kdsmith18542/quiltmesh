package tokenizer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

func TestChatTemplateSubsetSlicesFiltersAndNamespace(t *testing.T) {
	tpl, err := parseTemplate(`{%- set ns = namespace(last=0) -%}
{%- for m in messages[::-1] -%}
{%- set ns.last = ns.last + 1 -%}
{{- ns.last }}:{{ m.role }}={{ m.content|upper }};
{%- endfor -%}
{%- if add_generation_prompt %}{{ "gen" }}{% endif %}`)
	if err != nil {
		t.Fatalf("parse template: %v", err)
	}
	got, err := tpl.render([]ChatMessage{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "ok"}}, ChatOptions{AddGenerationPrompt: true})
	if err != nil {
		t.Fatalf("render template: %v", err)
	}
	if got != "1:assistant=OK;\n2:user=HI;gen" && got != "1:assistant=OK;2:user=HI;gen" {
		t.Fatalf("render = %q", got)
	}

	// String methods and Python-style slices used by Qwen/ChatML templates.
	tpl, err = parseTemplate(`{{- " a\\n b "|trim|split(" ")|last -}}|{{ "abcdef"[1:5:2] }}|{{ "messages"[::-1] }}|{{ "x<y"|tojson }}`)
	if err != nil {
		t.Fatalf("parse string template: %v", err)
	}
	got, err = tpl.render(nil, ChatOptions{})
	if err != nil {
		t.Fatalf("render string template: %v", err)
	}
	if got != `b|bd|segassem|"x<y"` && got != `b|bd|segassem|"x\u003cy"` {
		t.Fatalf("string template render = %q", got)
	}

	// Unsupported constructs fail closed and never execute arbitrary calls.
	for _, bad := range []string{
		`{% import "x" as y %}`,
		`{{ x is divisibleby }}`,
		`{% macro x() %}{{ x() }}{% endmacro %}{{ x() }}`,
		`{{ open("/etc/passwd") }}`,
		`{{ "x".__class__() }}`,
		`{% include "foo" %}`,
	} {
		tpl, err := parseTemplate(bad)
		if err == nil {
			if _, err = tpl.render([]ChatMessage{{Role: "user", Content: "hi"}}, ChatOptions{}); !errors.Is(err, ErrTemplateUnsupported) {
				t.Fatalf("bad template %q render err = %v", bad, err)
			}
		} else if !errors.Is(err, ErrTemplateUnsupported) {
			t.Fatalf("bad template %q parse err = %v", bad, err)
		}
	}
	// Missing map attributes resolve to undefined safely, like Jinja's
	// undefined value for optional message fields.
	tpl, err = parseTemplate(`{% if message.tool_calls %}bad{% else %}ok{% endif %}`)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := tpl.render(nil, ChatOptions{}); err != nil || got != "ok" {
		// template references message directly; not in scope -> undefined
		t.Fatalf("undefined branch = %q err=%v", got, err)
	}

	// Missing manifest template fails closed.
	var tok Tokenizer
	if _, err := tok.ApplyChatTemplate([]ChatMessage{{Role: "user", Content: "hi"}}, ChatOptions{}); !errors.Is(err, ErrTemplateUnsupported) {
		t.Fatalf("nil template err = %v", err)
	}
}

func TestChatTemplateFloatFilterAndComparisons(t *testing.T) {
	tpl, err := parseTemplate(`{%- set effort = "0.9"|float -%}
{{- effort }},{{- 1|float + 0.25 }},{{- "bad"|float -}}|
{%- if effort < 0.0 or effort > 0.99 -%}bad
{%- elif 0.2 <= effort and 1 > 0.5 -%}ok
{%- endif -%}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got, err := tpl.render(nil, ChatOptions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if got != "0.9,1.25,0.0|ok" {
		t.Fatalf("render = %q", got)
	}
}

func TestChatTemplateServiceEncodeChatUsesPinnedTemplate(t *testing.T) {
	syn := syntheticTokenizer(t)
	files := map[string][]byte{
		"tokenizer.json":        syn.tokenizerJSON,
		"tokenizer_config.json": syn.tokenizerConfig,
	}
	tok, err := Parse(syn.manifest.Tokenizer, files)
	if err != nil {
		t.Fatalf("parse tokenizer: %v", err)
	}
	rendered, err := tok.ApplyChatTemplate([]ChatMessage{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "ok"}}, ChatOptions{AddGenerationPrompt: true})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if rendered != "hiok" {
		t.Fatalf("rendered = %q", rendered)
	}
	ids, err := tok.Encode(rendered)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	// synthetic template concatenates contents: h+i merge -> 256, o, k
	if len(ids) != 3 || ids[0] != 256 {
		t.Fatalf("encoded = %v", ids)
	}
	// Parse rejects unsupported template syntax at load time.
	cfg := []byte(`{"chat_template":"{% include \"x\" %}"}`)
	spec := *syn.manifest.Tokenizer
	spec.TemplateHash = manifest.TemplateHashForChatTemplate(`{% include "x" %}`)
	spec.Files = append([]manifest.File(nil), syn.manifest.Tokenizer.Files...)
	spec.Files[1].Size = uint64(len(cfg))
	sum := sha256.Sum256(cfg)
	spec.Files[1].SHA256 = hex.EncodeToString(sum[:])
	badTok, err := Parse(&spec, map[string][]byte{
		"tokenizer.json":        syn.tokenizerJSON,
		"tokenizer_config.json": cfg,
	})
	if !errors.Is(err, ErrTemplateUnsupported) || badTok != nil {
		t.Fatalf("unsupported template parse = %v err=%v", badTok, err)
	}
}

// The wanted text is what Jinja prints with trim_blocks and lstrip_blocks.
func TestChatTemplateFeatures(t *testing.T) {
	messages := []ChatMessage{{Role: "system", Content: "s"}, {Role: "user", Content: "u <b>"}}
	for name, c := range map[string]struct{ src, want string }{
		"macro":             {`{% macro f(a, b='x') %}{{ a ~ b }}{% endmacro %}{{ f('1') }}|{{ f('1', b='2') }}`, "1x|12"},
		"macro scope":       {`{% set g = 'G' %}{% macro f() %}{{ g }}{{ m is defined }}{% endmacro %}{% for m in [1] %}{{ f() }}{% endfor %}`, "GFalse"},
		"block lines":       {"a\n  {% if true %}\n  b\n  {% endif %}\nc", "a\n  b\nc"},
		"kept space":        {"a {% if true %} b{% endif %}", "a  b"},
		"comment quote":     {`a{# it's "fine" #}b`, "ab"},
		"block set":         {`{% set x %}y{{ 1 }}{% endset %}[{{ x }}]`, "[y1]"},
		"generation":        {`{% generation %}x{% endgeneration %}`, "x"},
		"loop set is local": {`{% set x = 1 %}{% for m in messages %}{% set x = 2 %}{% endfor %}{{ x }}`, "1"},
		"loop filter":       {`{% for m in messages if m.role == 'user' %}{{ loop.length }}{{ m.role }}{% endfor %}`, "1user"},
		"loop neighbours":   {`{% for m in messages %}{{ loop.previtem is defined }}{{ loop.nextitem is defined }} {% endfor %}`, "FalseTrue TrueFalse "},
		"pairs":             {`{% for k, v in {'b': 1, 'a': 2} | dictsort %}{{ k }}{{ v }}{% endfor %}`, "a2b1"},
		"lists":             {`{% for x in [1] + [none] %}{{ x }}{% endfor %}{{ 'a' in ('a', 'b') }}`, "1NoneTrue"},
		"get":               {`{{ messages[0].get('x') is none }}{{ messages[0]['role'] }}`, "Truesystem"},
		"default":           {`{{ x | default('d') }}{{ '' | default('e', true) }}{{ '' | default('f') }}`, "de"},
		"sort":              {`{% for x in [{'p': 2}, {'p': 1}] | sort(attribute='p') %}{{ x.p }}{% endfor %}`, "12"},
		"tojson":            {`{{ messages[1].content | tojson(ensure_ascii=False) }}`, `"u <b>"`},
		"is binds tightest": {`{{ 'a' ~ 'b' is string }}`, "aTrue"},
		"no else":           {`[{{ 'x' if false }}]`, "[]"},
		"date":              {`{{ strftime_now('%Y-%m-%d, %B') }}{{ '07' | int }}`, "2026-01-02, January7"},
	} {
		tpl, err := parseTemplate(c.src)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got, err := tpl.render(messages, ChatOptions{Now: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)})
		if err != nil || got != c.want {
			t.Errorf("%s: got %q (%v), want %q", name, got, err, c.want)
		}
	}
}

func TestChatTemplateBounds(t *testing.T) {
	double := `{% set n = namespace(x='aaaaaaaaaaaaaaaa') %}{% for i in range(60) %}{% set n.x = n.x + n.x %}{% endfor %}`
	for name, c := range map[string]struct {
		src  string
		want error
	}{
		"text doubling": {double, ErrInvalidText},
		"list doubling": {`{% set n = namespace(x=[1]) %}{% for i in range(60) %}{% set n.x = n.x + n.x %}{% endfor %}`, ErrTemplateUnsupported},
		"refusal":       {`{{ raise_exception('no') }}`, ErrInvalidText},
	} {
		tpl, err := parseTemplate(c.src)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := tpl.render(nil, ChatOptions{}); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// parseSeparate parses a tokenizer whose template and config are separate files.
func parseSeparate(t *testing.T, doc map[string]any, template, config string) (*Tokenizer, error) {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"tokenizer.json": raw, "chat_template.jinja": []byte(template), configFile: []byte(config)}
	spec := &manifest.TokenizerSpec{Format: manifest.TokenizerFormatHFBPE, TokenizerPath: "tokenizer.json",
		TemplatePath: "chat_template.jinja", TemplateHash: manifest.TemplateHashForChatTemplate(template)}
	for path, body := range files {
		sum := sha256.Sum256(body)
		spec.Files = append(spec.Files, manifest.File{Path: path, Size: uint64(len(body)), SHA256: hex.EncodeToString(sum[:])})
	}
	return Parse(spec, files)
}

func TestByteFallbackTokenizerWithASeparateTemplate(t *testing.T) {
	vocab := map[string]uint64{"\u2581": 300, "h": 301, "i": 302, "hi": 303, "\u2581hi": 304}
	for i := range 256 {
		vocab[fmt.Sprintf("<0x%02X>", i)] = uint64(i)
	}
	doc := func() map[string]any {
		return map[string]any{
			"normalizer":     map[string]any{"type": "Replace", "pattern": map[string]any{"String": " "}, "content": "\u2581"},
			"pre_tokenizer":  map[string]any{"type": "Split", "pattern": map[string]any{"String": " "}, "behavior": "MergedWithPrevious"},
			"post_processor": map[string]any{"type": "TemplateProcessing", "special_tokens": map[string]any{}},
			"decoder": map[string]any{"type": "Sequence", "decoders": []any{
				map[string]any{"type": "Replace", "pattern": map[string]any{"String": "\u2581"}, "content": " "},
				map[string]any{"type": "ByteFallback"}, map[string]any{"type": "Fuse"}}},
			"added_tokens": []any{map[string]any{"id": 400, "content": "<bos>", "special": true}},
			"model": map[string]any{"type": "BPE", "byte_fallback": true, "vocab": vocab,
				"merges": [][]string{{"h", "i"}, {"\u2581", "hi"}}},
		}
	}
	tok, err := parseSeparate(t, doc(), "{{ bos_token }}{{ messages[0].content }}", `{"bos_token": {"content": "<bos>"}}`)
	if err != nil {
		t.Fatal(err)
	}
	text, err := tok.ApplyChatTemplate([]ChatMessage{{Role: "user", Content: "hi hi\u00e9"}}, ChatOptions{})
	if err != nil || text != "<bos>hi hi\u00e9" {
		t.Fatalf("%q %v", text, err)
	}
	ids, err := tok.Encode(text)
	if want := []uint64{400, 303, 304, 0xc3, 0xa9}; err != nil || fmt.Sprint(ids) != fmt.Sprint(want) {
		t.Fatalf("got %v (%v), want %v", ids, err, want)
	}
	if back, err := tok.Decode(ids); err != nil || back != "hi hi\u00e9" {
		t.Fatalf("%q %v", back, err)
	}
	if back, _ := tok.Decode([]uint64{0xc3, 303}); back != "\uFFFDhi" {
		t.Fatalf("broken character: %q", back)
	}
	bad := doc()
	bad["normalizer"] = map[string]any{"type": "NFC"}
	if _, err := parseSeparate(t, bad, "x", "{}"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("another normalizer: %v", err)
	}
}

func TestTemplateMuseConstructs(t *testing.T) {
	src := `{{ false is sameas false }}:{{ none is sameas false }}:{{ missing is not sameas false }}:{{ ['b','a','B','a'] | unique(case_sensitive=true) | sort(case_sensitive=true) | join(',') }}:{{ '<|x|>' | replace('<|', '< |') }}`
	tpl, err := parseTemplate(src)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got, err := tpl.render(nil, ChatOptions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	const want = `True:False:True:B,a,b:< |x|>`
	if got != want {
		t.Fatalf("render = %q, want %q", got, want)
	}
}

func TestTemplateProcessingPostProcessorIsAccepted(t *testing.T) {
	syn := syntheticTokenizer(t)
	var doc map[string]any
	if err := json.Unmarshal(syn.tokenizerJSON, &doc); err != nil {
		t.Fatal(err)
	}
	doc["post_processor"] = map[string]any{
		"type": "TemplateProcessing",
		"single": []any{
			map[string]any{"SpecialToken": map[string]any{"id": "<|im_start|>", "type_id": 0}},
			map[string]any{"Sequence": map[string]any{"id": "A", "type_id": 0}},
		},
		"pair": []any{},
		"special_tokens": map[string]any{
			"<|im_start|>": map[string]any{"id": "<|im_start|>", "ids": []int{300}, "tokens": []string{"<|im_start|>"}},
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	spec := *syn.manifest.Tokenizer
	spec.Files = append([]manifest.File(nil), syn.manifest.Tokenizer.Files...)
	sum := sha256.Sum256(raw)
	spec.Files[0].Size = uint64(len(raw))
	spec.Files[0].SHA256 = hex.EncodeToString(sum[:])
	tok, err := Parse(&spec, map[string][]byte{"tokenizer.json": raw, "tokenizer_config.json": syn.tokenizerConfig})
	if err != nil {
		t.Fatalf("parse with TemplateProcessing: %v", err)
	}
	if ids, err := tok.Encode("hi"); err != nil || len(ids) != 1 || ids[0] != 256 {
		t.Fatalf("encode = %v, %v", ids, err)
	}
	doc["post_processor"] = map[string]any{"type": "TemplateProcessing", "single": []any{"bad"}}
	raw, _ = json.Marshal(doc)
	sum = sha256.Sum256(raw)
	spec.Files[0].Size = uint64(len(raw))
	spec.Files[0].SHA256 = hex.EncodeToString(sum[:])
	if _, err := Parse(&spec, map[string][]byte{"tokenizer.json": raw, "tokenizer_config.json": syn.tokenizerConfig}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("malformed TemplateProcessing err = %v", err)
	}
}
