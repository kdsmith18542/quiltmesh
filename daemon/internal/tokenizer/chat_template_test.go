package tokenizer

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"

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
		`{% macro x() %}hi{% endmacro %}`,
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
