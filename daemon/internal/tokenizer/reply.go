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
	if _, ok := t.addedID("<|eom|>"); ok {
		if _, ok := t.addedID("<|eot|>"); ok {
			return t.decodeMuse(output)
		}
	}
	if _, ok := t.addedID("<|content_thinking|>"); ok {
		if _, ok := t.addedID("<|content_text|>"); ok {
			return t.decodeInkling(output)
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

// decodeMuse reads the message turns Muse Glimmer writes: a header naming the
// recipient before <|message|>, then content ending at <|eom|> (reasoning) or
// <|eot|> (answer). Some checkpoints skip the header for reasoning and continue
// straight into it after the generation prefix, ending at <|eom|>.
func (t *Tokenizer) decodeMuse(output []uint64) (Reply, error) {
	start, hasStart := t.addedID("<|start|>")
	message, hasMessage := t.addedID("<|message|>")
	eom, _ := t.addedID("<|eom|>")
	eot, _ := t.addedID("<|eot|>")
	var thinking, text strings.Builder
	var header, body []uint64
	inBody, afterStart := false, false
	recipient := ""
	flush := func(ids []uint64, toThinking bool) error {
		if len(ids) == 0 {
			return nil
		}
		s, err := t.Decode(ids)
		if err != nil {
			return err
		}
		if toThinking {
			thinking.WriteString(s)
		} else {
			text.WriteString(s)
		}
		return nil
	}
	setRecipient := func(ids []uint64) error {
		s, err := t.Decode(ids)
		if err != nil {
			return err
		}
		switch {
		case strings.Contains(s, "to="):
			if strings.Contains(s, "to=self") {
				recipient = "self"
			} else {
				recipient = "user"
			}
		default:
			recipient = ""
		}
		return nil
	}
	for _, id := range output {
		switch {
		case hasStart && id == start:
			header, body, inBody, recipient, afterStart = nil, nil, false, "", true
		case hasMessage && id == message:
			if err := setRecipient(header); err != nil {
				return Reply{}, err
			}
			header, body, inBody, afterStart = nil, nil, true, false
		case id == eom || id == eot:
			if inBody {
				if err := flush(body, recipient == "self"); err != nil {
					return Reply{}, err
				}
			} else if err := flush(header, true); err != nil { // reasoning without a header
				return Reply{}, err
			}
			header, body, inBody, recipient, afterStart = nil, nil, false, "", false
		case afterStart:
			// <|start|> is followed by the assistant role name, then the
			// recipient; neither is content.
			afterStart = false
			if s, err := t.Decode([]uint64{id}); err != nil {
				return Reply{}, err
			} else if strings.TrimSpace(s) != "assistant" {
				header = append(header, id)
			}
		case inBody:
			body = append(body, id)
		default:
			header = append(header, id)
		}
	}
	if len(body) > 0 {
		if err := flush(body, recipient == "self"); err != nil {
			return Reply{}, err
		}
	} else if !inBody && len(header) > 0 {
		// While the reply is still streaming, show implicit reasoning as it
		// arrives; a header naming a recipient is not content.
		if s, err := t.Decode(header); err == nil && !strings.Contains(s, "to=") {
			thinking.WriteString(s)
		} else if err != nil {
			return Reply{}, err
		}
	}
	return Reply{
		Thinking: strings.TrimLeftFunc(thinking.String(), unicode.IsSpace),
		Text:     strings.TrimLeftFunc(text.String(), unicode.IsSpace),
	}, nil
}

// decodeInkling reads the labelled content blocks Inkling 2 Mini writes.
// Reasoning sits between <|content_thinking|> and <|end_message|>, the answer
// between <|content_text|> and <|end_message|>; role and end-of-sampling
// markers are not content. Output without those markers is plain text.
func (t *Tokenizer) decodeInkling(output []uint64) (Reply, error) {
	thinkingTok, _ := t.addedID("<|content_thinking|>")
	textTok, _ := t.addedID("<|content_text|>")
	endTok, hasEnd := t.addedID("<|end_message|>")
	const (
		modeNone = iota
		modeThinking
		modeText
	)
	mode, sawMarker := modeNone, false
	var thoughts, answer []uint64
	for _, id := range output {
		switch {
		case id == thinkingTok:
			mode, sawMarker = modeThinking, true
		case id == textTok:
			mode, sawMarker = modeText, true
		case hasEnd && id == endTok:
			mode = modeNone
		case mode == modeThinking:
			thoughts = append(thoughts, id)
		case mode == modeText:
			answer = append(answer, id)
		}
	}
	if !sawMarker {
		text, err := t.Decode(output)
		if err != nil {
			return Reply{}, err
		}
		return Reply{Text: strings.TrimLeftFunc(text, unicode.IsSpace)}, nil
	}
	thought, err := t.Decode(thoughts)
	if err != nil {
		return Reply{}, err
	}
	text, err := t.Decode(answer)
	if err != nil {
		return Reply{}, err
	}
	return Reply{
		Thinking: strings.TrimLeftFunc(thought, unicode.IsSpace),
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
