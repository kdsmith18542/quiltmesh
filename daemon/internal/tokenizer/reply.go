package tokenizer

import (
	"context"
	"strings"
	"unicode"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

// Reply is a model's output with its reasoning kept apart from its answer.
type Reply struct {
	Thinking string
	Text     string
}

// thinkingMarkers are the token pairs models write around their reasoning, and
// the label some put after the opening one.
var thinkingMarkers = []struct{ open, close, label string }{
	{"<think>", "</think>", ""},
	{"[THINK]", "[/THINK]", ""},
	{"<|channel>", "<channel|>", "thought\n"},
}

func (t *Tokenizer) addedID(content string) (uint64, bool) {
	for _, a := range t.added {
		if a.content == content {
			return a.id, true
		}
	}
	return 0, false
}

// DecodeReply decodes output, which the model wrote after prompt. Decoding a
// longer output of the same prompt only extends both parts, apart from a
// trailing incomplete character.
func (t *Tokenizer) DecodeReply(prompt, output []uint64) (Reply, error) {
	if t == nil {
		return Reply{}, ErrInvalidFormat
	}
	if channel, ok := t.addedID("<|channel|>"); ok {
		if message, ok := t.addedID("<|message|>"); ok {
			return t.decodeChannels(output, channel, message)
		}
	}
	for _, m := range thinkingMarkers {
		open, ok := t.addedID(m.open)
		if !ok {
			continue
		}
		if end, ok := t.addedID(m.close); ok {
			return t.decodeThinking(prompt, output, open, end, m.label)
		}
	}
	text, err := t.Decode(output)
	return Reply{Text: text}, err
}

// decodeThinking splits output at the marker pair. Only reasoning that comes
// before the answer counts, so an answer may mention the markers.
func (t *Tokenizer) decodeThinking(prompt, output []uint64, open, end uint64, label string) (Reply, error) {
	thinking := false
	for i := len(prompt) - 1; i >= 0; i-- {
		if _, added := t.addedByID[prompt[i]]; added {
			thinking = prompt[i] == open
			break
		}
	}
	answer := output
	if !thinking {
		for i, id := range output {
			if id == open {
				thinking, answer = true, output[i+1:]
				break
			}
			if text, err := t.Decode(output[i : i+1]); err != nil || strings.TrimSpace(text) != "" {
				break
			}
		}
	}
	if !thinking {
		text, err := t.Decode(output)
		if strings.TrimSpace(text) == "" {
			text = "" // reasoning may still follow
		}
		return Reply{Text: text}, err
	}
	thoughts := answer
	answer = nil
	for i, id := range thoughts {
		if id == end {
			thoughts, answer = thoughts[:i], thoughts[i+1:]
			break
		}
	}
	thought, err := t.Decode(thoughts)
	if err != nil {
		return Reply{}, err
	}
	if label != "" && len(thought) < len(label) && strings.HasPrefix(label, thought) {
		thought = "" // the label is still being written
	}
	text, err := t.Decode(answer)
	if err != nil {
		return Reply{}, err
	}
	return Reply{
		Thinking: strings.TrimLeftFunc(strings.TrimPrefix(thought, label), unicode.IsSpace),
		Text:     strings.TrimLeftFunc(text, unicode.IsSpace),
	}, nil
}

// decodeChannels splits output written as messages, each a header naming a
// channel followed by its content. The analysis channel is reasoning.
func (t *Tokenizer) decodeChannels(output []uint64, channel, message uint64) (Reply, error) {
	start, hasStart := t.addedID("<|start|>")
	var thoughts, answer, name []uint64
	header, named, thinking := false, false, false
	for _, id := range output {
		switch {
		case hasStart && id == start:
			header, named, thinking, name = true, false, false, nil
		case id == channel:
			header, named, name = true, true, nil
		case id == message:
			text, err := t.Decode(name)
			if err != nil {
				return Reply{}, err
			}
			thinking = named && strings.HasPrefix(strings.TrimSpace(text), "analysis")
			header = false
		case header:
			name = append(name, id)
		case thinking:
			thoughts = append(thoughts, id)
		default:
			answer = append(answer, id)
		}
	}
	thought, err := t.Decode(thoughts)
	if err != nil {
		return Reply{}, err
	}
	text, err := t.Decode(answer)
	return Reply{Thinking: thought, Text: text}, err
}

// DecodeReply decodes a chat reply using verified signed-manifest assets.
func (s *Service) DecodeReply(ctx context.Context, m manifest.Manifest, prompt, output []uint64) (Reply, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tok, err := s.load(ctx, &m)
	if err != nil {
		return Reply{}, err
	}
	return tok.DecodeReply(prompt, output)
}
