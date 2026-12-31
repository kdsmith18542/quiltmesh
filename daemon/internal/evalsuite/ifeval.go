package evalsuite

// The checks below follow the strict mode of the IFEval reference
// (google-research/instruction_following_eval). Instructions that need a
// language detector or a sentence or word tokenizer are not implemented; prompts
// using one are skipped and counted, for both models alike.

import (
	"encoding/json"
	"regexp"
	"strings"
)

type ifArgs struct {
	Keywords        []string `json:"keywords"`
	Keyword         string   `json:"keyword"`
	Frequency       int      `json:"frequency"`
	Relation        string   `json:"relation"`
	ForbiddenWords  []string `json:"forbidden_words"`
	Letter          string   `json:"letter"`
	LetFrequency    int      `json:"let_frequency"`
	LetRelation     string   `json:"let_relation"`
	NumParagraphs   int      `json:"num_paragraphs"`
	NumWords        int      `json:"num_words"`
	NthParagraph    int      `json:"nth_paragraph"`
	FirstWord       string   `json:"first_word"`
	NumPlaceholders int      `json:"num_placeholders"`
	PostscriptMark  string   `json:"postscript_marker"`
	NumBullets      int      `json:"num_bullets"`
	NumHighlights   int      `json:"num_highlights"`
	SectionSplitter string   `json:"section_spliter"`
	NumSections     int      `json:"num_sections"`
	PromptToRepeat  string   `json:"prompt_to_repeat"`
	EndPhrase       string   `json:"end_phrase"`
}

var (
	wordRE       = regexp.MustCompile(`[\p{L}\p{N}_]+`)
	placeholder  = regexp.MustCompile(`\[.*?\]`)
	bulletStar   = regexp.MustCompile(`(?m)^\s*\*[^\*].*$`)
	bulletDash   = regexp.MustCompile(`(?m)^\s*-.*$`)
	highlight    = regexp.MustCompile(`\*[^\n\*]*\*`)
	doubleLight  = regexp.MustCompile(`\*\*[^\n\*]*\*\*`)
	paragraphSep = regexp.MustCompile(`\s?\*\*\*\s?`)
	titleRE      = regexp.MustCompile(`<<[^\n]+>>`)
)

func compare(n, limit int, relation string) bool {
	if relation == "less than" {
		return n < limit
	}
	return n >= limit
}

// pattern compiles s case-insensitively, taking it literally if it is no regexp.
func pattern(s string) *regexp.Regexp {
	if re, err := regexp.Compile("(?i)" + s); err == nil {
		return re
	}
	return regexp.MustCompile("(?i)" + regexp.QuoteMeta(s))
}

var ifChecks = map[string]func(a ifArgs, v string) bool{
	"keywords:existence": func(a ifArgs, v string) bool {
		for _, k := range a.Keywords {
			if !pattern(k).MatchString(v) {
				return false
			}
		}
		return true
	},
	"keywords:frequency": func(a ifArgs, v string) bool {
		return compare(len(pattern(a.Keyword).FindAllString(v, -1)), a.Frequency, a.Relation)
	},
	"keywords:forbidden_words": func(a ifArgs, v string) bool {
		for _, w := range a.ForbiddenWords {
			if pattern(`\b` + w + `\b`).MatchString(v) {
				return false
			}
		}
		return true
	},
	"keywords:letter_frequency": func(a ifArgs, v string) bool {
		n := strings.Count(strings.ToLower(v), strings.ToLower(a.Letter))
		return compare(n, a.LetFrequency, a.LetRelation)
	},
	"length_constraints:number_words": func(a ifArgs, v string) bool {
		return compare(len(wordRE.FindAllString(v, -1)), a.NumWords, a.Relation)
	},
	"length_constraints:number_paragraphs": func(a ifArgs, v string) bool {
		parts := paragraphSep.Split(v, -1)
		n := len(parts)
		for i, p := range parts {
			if strings.TrimSpace(p) == "" {
				if i != 0 && i != len(parts)-1 {
					return false
				}
				n--
			}
		}
		return n == a.NumParagraphs
	},
	"length_constraints:nth_paragraph_first_word": func(a ifArgs, v string) bool {
		parts := strings.Split(v, "\n\n")
		n := len(parts)
		for _, p := range parts {
			if strings.TrimSpace(p) == "" {
				n--
			}
		}
		if a.NthParagraph < 1 || a.NthParagraph > n {
			return false
		}
		fields := strings.Fields(parts[a.NthParagraph-1])
		if len(fields) == 0 {
			return false
		}
		word := strings.TrimLeft(strings.TrimLeft(fields[0], "'"), `"`)
		if i := strings.IndexAny(word, `.,?!'"`); i >= 0 {
			word = word[:i]
		}
		return n == a.NumParagraphs && strings.ToLower(word) == strings.ToLower(a.FirstWord)
	},
	"detectable_content:number_placeholders": func(a ifArgs, v string) bool {
		return len(placeholder.FindAllString(v, -1)) >= a.NumPlaceholders
	},
	"detectable_content:postscript": func(a ifArgs, v string) bool {
		p := `\s*` + strings.ToLower(a.PostscriptMark) + `.*$`
		switch a.PostscriptMark {
		case "P.P.S":
			p = `\s*p\.\s?p\.\s?s.*$`
		case "P.S.":
			p = `\s*p\.\s?s\..*$`
		}
		return pattern("(?m)" + p).MatchString(strings.ToLower(v))
	},
	"detectable_format:number_bullet_lists": func(a ifArgs, v string) bool {
		return len(bulletStar.FindAllString(v, -1))+len(bulletDash.FindAllString(v, -1)) == a.NumBullets
	},
	"detectable_format:constrained_response": func(_ ifArgs, v string) bool {
		for _, s := range []string{"My answer is yes.", "My answer is no.", "My answer is maybe."} {
			if strings.Contains(v, s) {
				return true
			}
		}
		return false
	},
	"detectable_format:number_highlighted_sections": func(a ifArgs, v string) bool {
		n := 0
		for _, h := range highlight.FindAllString(v, -1) {
			if strings.TrimSpace(strings.Trim(h, "*")) != "" {
				n++
			}
		}
		for _, h := range doubleLight.FindAllString(v, -1) {
			if strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(h, "**"), "**")) != "" {
				n++
			}
		}
		return n >= a.NumHighlights
	},
	"detectable_format:multiple_sections": func(a ifArgs, v string) bool {
		re, err := regexp.Compile(`\s?` + a.SectionSplitter + `\s?\d+\s?`)
		return err == nil && len(re.Split(v, -1))-1 >= a.NumSections
	},
	"detectable_format:json_format": func(_ ifArgs, v string) bool {
		v = strings.TrimSpace(v)
		for _, p := range []string{"```json", "```Json", "```JSON", "```"} {
			v = strings.TrimPrefix(v, p)
		}
		return json.Valid([]byte(strings.TrimSpace(strings.TrimSuffix(v, "```"))))
	},
	"detectable_format:title": func(_ ifArgs, v string) bool {
		for _, t := range titleRE.FindAllString(v, -1) {
			if strings.TrimSpace(strings.TrimRight(strings.TrimLeft(t, "<"), ">")) != "" {
				return true
			}
		}
		return false
	},
	"combination:two_responses": func(_ ifArgs, v string) bool {
		parts := strings.Split(v, "******")
		var got []string
		for i, p := range parts {
			if s := strings.TrimSpace(p); s != "" {
				got = append(got, s)
			} else if i != 0 && i != len(parts)-1 {
				return false
			}
		}
		return len(got) == 2 && got[0] != got[1]
	},
	"combination:repeat_prompt": func(a ifArgs, v string) bool {
		return strings.HasPrefix(strings.ToLower(strings.TrimSpace(v)), strings.ToLower(strings.TrimSpace(a.PromptToRepeat)))
	},
	"startend:end_checker": func(a ifArgs, v string) bool {
		v = strings.ToLower(strings.Trim(strings.TrimSpace(v), `"`))
		return strings.HasSuffix(v, strings.ToLower(strings.TrimSpace(a.EndPhrase)))
	},
	"startend:quotation": func(_ ifArgs, v string) bool {
		v = strings.TrimSpace(v)
		return len(v) > 1 && v[0] == '"' && v[len(v)-1] == '"'
	},
	"punctuation:no_comma": func(_ ifArgs, v string) bool { return !strings.Contains(v, ",") },
}
