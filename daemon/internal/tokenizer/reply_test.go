package tokenizer

import (
	"strings"
	"testing"
)

// replyTokenizer has one token per listed piece; added pieces are markers.
func replyTokenizer(added []string, pieces ...string) (*Tokenizer, func(string) []uint64) {
	t := &Tokenizer{idToToken: map[uint64]string{}, addedByID: map[uint64]addedToken{}}
	ids := map[string]uint64{}
	for _, p := range added {
		id := uint64(len(ids))
		a := addedToken{id: id, content: p, special: p != "</think>"}
		ids[p], t.addedByID[id] = id, a
		t.added = append(t.added, a)
	}
	for _, p := range pieces {
		id := uint64(len(ids))
		ids[p] = id
		t.idToToken[id] = strings.NewReplacer(" ", "\u0120", "\n", "\u010a").Replace(p)
	}
	return t, func(s string) []uint64 {
		var out []uint64
		for _, p := range strings.Split(s, "~") {
			if p != "" {
				id, ok := ids[p]
				if !ok {
					panic("unknown piece " + p)
				}
				out = append(out, id)
			}
		}
		return out
	}
}

func TestDecodeReplySeparatesThinking(t *testing.T) {
	think, thinkIDs := replyTokenizer([]string{"<turn>", "<think>", "</think>"}, "a", " b", "\n", "assistant")
	gemma, gemmaIDs := replyTokenizer([]string{"<|turn>", "<|channel>", "<channel|>"}, "a", " b", "thought", "\n", "model")
	harmony, harmonyIDs := replyTokenizer([]string{"<|start|>", "<|channel|>", "<|message|>", "<|end|>"}, "a", " b", "analysis", "final", "assistant")
	muse, museIDs := replyTokenizer([]string{"<|start|>", "<|message|>", "<|eom|>", "<|eot|>"}, "assistant", " to=self", " to=user", "a", " b", "thought", "answer", "\n")
	inkling, inklingIDs := replyTokenizer([]string{"<|message_model|>", "<|content_thinking|>", "<|content_text|>", "<|end_message|>", "<|content_model_end_sampling|>"}, "a", " b", "thought", "answer", "\n")
	for _, c := range []struct {
		name            string
		tok             *Tokenizer
		ids             func(string) []uint64
		prompt, output  string
		thinking, reply string
	}{
		{"opened by the prompt", think, thinkIDs, "<turn>~assistant~\n~<think>~\n", "a~ b~</think>~\n~\n~a", "a b", "a"},
		{"out of budget", think, thinkIDs, "<turn>~<think>", "a~ b", "a b", ""},
		{"turned off", think, thinkIDs, "<turn>~<think>~</think>", "a~ b", "", "a b"},
		{"an earlier turn's marker", think, thinkIDs, "<think>~a~<turn>~assistant~\n", "a", "", "a"},
		{"opened by the model", think, thinkIDs, "<turn>", "\n~<think>~a~</think>~ b", "a", "b"},
		{"named in the answer", think, thinkIDs, "<turn>~<think>~</think>", "a~<think>~ b", "", "a b"},
		{"closed again in the answer", think, thinkIDs, "<turn>~<think>", "a~</think>~a~</think>", "a", "a</think>"},
		{"labelled", gemma, gemmaIDs, "<|turn>~model~\n", "<|channel>~thought~\n~a~<channel|>~a~ b", "a", "a b"},
		{"channels", harmony, harmonyIDs, "<|start|>~assistant", "<|channel|>~analysis~<|message|>~a~ b~<|end|>~<|start|>~assistant~<|channel|>~final~<|message|>~a", "a b", "a"},
		{"muse", muse, museIDs, "<|start|>~assistant", " to=self~<|message|>~a~ b~<|eom|>~<|start|>~assistant~ to=user~<|message|>~answer~<|eot|>", "a b", "answer"},
		{"muse implicit reasoning", muse, museIDs, "<|start|>~assistant", "thought~<|eom|>~<|start|>~assistant~ to=user~<|message|>~a~ b~<|eot|>", "thought", "a b"},
		{"muse answer only", muse, museIDs, "<|start|>~assistant", " to=user~<|message|>~answer~<|eot|>", "", "answer"},
		{"inkling thinking then answer", inkling, inklingIDs, "", "<|message_model|>~<|content_thinking|>~thought~<|end_message|>~<|message_model|>~<|content_text|>~answer~<|end_message|>~<|content_model_end_sampling|>", "thought", "answer"},
		{"inkling answer only", inkling, inklingIDs, "", "<|message_model|>~<|content_text|>~a~ b~<|end_message|>~<|content_model_end_sampling|>", "", "a b"},
		{"inkling reasoning only", inkling, inklingIDs, "", "<|message_model|>~<|content_thinking|>~thought~<|end_message|>", "thought", ""},
		{"inkling plain fallback", inkling, inklingIDs, "", "a~ b", "", "a b"},
	} {
		prompt, output := c.ids(c.prompt), c.ids(c.output)
		got, err := c.tok.DecodeReply(prompt, output)
		if err != nil || got.Thinking != c.thinking || got.Text != c.reply {
			t.Errorf("%s: got %+v, %v", c.name, got, err)
		}
		// A stream shows each part as it grows and cannot take text back.
		var last Reply
		for n := range output {
			part, err := c.tok.DecodeReply(prompt, output[:n+1])
			if err != nil || !strings.HasPrefix(part.Thinking, last.Thinking) || !strings.HasPrefix(part.Text, last.Text) {
				t.Errorf("%s: %d tokens gave %+v after %+v, %v", c.name, n+1, part, last, err)
			}
			last = part
		}
	}
}
