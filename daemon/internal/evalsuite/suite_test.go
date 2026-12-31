package evalsuite

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func file(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "data.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func only(t *testing.T, task, line string) Item {
	t.Helper()
	d, err := Load(task, file(t, line), 0)
	if err != nil {
		t.Fatal(err)
	}
	return d.Items[0]
}

func TestMMLUAnswer(t *testing.T) {
	it := only(t, MMLU, `{"question":"2+2?","choices":["1","4","3","5"],"answer":1}`)
	for reply, want := range map[string]bool{
		"Answer: B": true, "B": true, "**B**. 4": true, "The answer is (B).": true,
		"Answer: A, no. Answer: B": true, "Answer: C": false,
		"A careful look shows nothing": false, "Because of B-trees": false, "": false,
	} {
		if it.Right(reply) != want {
			t.Errorf("%q: got %v", reply, !want)
		}
	}
}

func TestGSM8KAnswer(t *testing.T) {
	it := only(t, GSM8K, `{"question":"q","answer":"work\n#### 1,200"}`)
	for reply, want := range map[string]bool{
		"#### 1200": true, "so it is $1,200.00.": true, "#### 1,200\n": true,
		"1200 then #### 12": false, "no number": false,
	} {
		if it.Right(reply) != want {
			t.Errorf("%q: got %v", reply, !want)
		}
	}
}

func TestIFEvalChecks(t *testing.T) {
	for _, c := range []struct {
		id      string
		args    ifArgs
		yes, no string
	}{
		{"keywords:existence", ifArgs{Keywords: []string{"sea"}}, "The Sea", "lake"},
		{"keywords:frequency", ifArgs{Keyword: "a", Frequency: 2, Relation: "less than"}, "a", "a a"},
		{"keywords:forbidden_words", ifArgs{ForbiddenWords: []string{"cat"}}, "category", "a cat."},
		{"keywords:letter_frequency", ifArgs{Letter: "z", LetFrequency: 2, LetRelation: "at least"}, "Zz", "z"},
		{"length_constraints:number_words", ifArgs{NumWords: 3, Relation: "at least"}, "one two three", "one two"},
		{"length_constraints:number_paragraphs", ifArgs{NumParagraphs: 2}, "a\n***\nb", "a\n\nb"},
		{"length_constraints:nth_paragraph_first_word", ifArgs{NumParagraphs: 2, NthParagraph: 2, FirstWord: "so"}, "a\n\n\"So, b", "a\n\nb so"},
		{"detectable_content:number_placeholders", ifArgs{NumPlaceholders: 2}, "[a] [b]", "[a]"},
		{"detectable_content:postscript", ifArgs{PostscriptMark: "P.S."}, "Hi\nP.S. bye", "Hi PS"},
		{"detectable_format:number_bullet_lists", ifArgs{NumBullets: 2}, "* a\n- b", "* a"},
		{"detectable_format:constrained_response", ifArgs{}, "My answer is no.", "No."},
		{"detectable_format:number_highlighted_sections", ifArgs{NumHighlights: 1}, "*a*", "a"},
		{"detectable_format:multiple_sections", ifArgs{SectionSplitter: "PART", NumSections: 2}, "PART 1 a PART 2 b", "PART 1 a"},
		{"detectable_format:json_format", ifArgs{}, "```json\n{\"a\":1}\n```", "{a}"},
		{"detectable_format:title", ifArgs{}, "<<A title>>", "A title"},
		{"combination:two_responses", ifArgs{}, "a\n******\nb", "a\n******\na"},
		{"combination:repeat_prompt", ifArgs{PromptToRepeat: "Say hi"}, "say hi\nhi", "hi"},
		{"startend:end_checker", ifArgs{EndPhrase: "Bye now"}, "\"ok, bye now\"", "bye"},
		{"startend:quotation", ifArgs{}, "\"x\"", "x"},
		{"punctuation:no_comma", ifArgs{}, "a b", "a, b"},
	} {
		check := ifChecks[c.id]
		if check == nil || !check(c.args, c.yes) || check(c.args, c.no) {
			t.Errorf("%s: wrong result", c.id)
		}
	}
}

func TestLoadSkipsUnsupportedAndChoosesByContent(t *testing.T) {
	a := `{"prompt":"a","instruction_id_list":["punctuation:no_comma"],"kwargs":[{}]}`
	b := `{"prompt":"b","instruction_id_list":["punctuation:no_comma"],"kwargs":[{"num_words":null}]}`
	c := `{"prompt":"c","instruction_id_list":["language:response_language"],"kwargs":[{}]}`
	first, err := Load(IFEval, file(t, a, b, c), 1)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Load(IFEval, file(t, c, b, a), 1)
	if err != nil {
		t.Fatal(err)
	}
	if first.Skipped != 1 || len(first.Items) != 1 || first.Items[0].Prompt != second.Items[0].Prompt {
		t.Fatalf("got %+v and %+v", first, second)
	}
}

func TestRunStopsOnServerError(t *testing.T) {
	d := Data{Items: []Item{{"q", func(string) bool { return true }}}}
	_, err := Run(context.Background(), d, func(context.Context, string) (string, error) {
		return "", errors.New("down")
	}, nil)
	if err == nil {
		t.Fatal("no error")
	}
}

func TestCompare(t *testing.T) {
	report := func(acc float64) Report {
		r := Report{Suite: Name, Tasks: map[string]Result{}}
		for _, task := range Tasks {
			r.Tasks[task] = Result{SHA256: "x", N: 100, Accuracy: acc}
		}
		r.SetScore()
		return r
	}
	for acc, want := range map[float64]string{0.77: "pass", 0.72: "over target", 0.60: "fail"} {
		c, err := Compare(report(acc), report(0.80))
		if err != nil || c.Verdict != want {
			t.Errorf("%v: %v %v", acc, c.Verdict, err)
		}
	}
	other := report(0.8)
	other.Tasks[MMLU] = Result{SHA256: "y", N: 100}
	if _, err := Compare(other, report(0.8)); err == nil {
		t.Error("compared different data")
	}
	partial := report(0.8)
	delete(partial.Tasks, IFEval)
	partial.SetScore()
	if _, err := Compare(partial, report(0.8)); err == nil {
		t.Error("compared a partial report")
	}
}
