package outbound

import (
	"strings"
	"unicode/utf8"
)

// AskMaxRunes is the most a question to the owner says (FrIDE holds its
// own to the same, orchestrator.QuestionMax): one or two short
// sentences. What a run says beyond it goes to the question's details.
const AskMaxRunes = 280

// askOptionRunes is the longest answer a quick option derived from an
// A-or-B question may be.
const askOptionRunes = 60

// Ask is a question to the owner as every place shows it: the short
// question, the answers to tap, and the rest, collapsed.
type Ask struct {
	Question string
	Options  []string
	Details  string
}

// ShortAsk is a question to the owner: question, options and details as
// the asker gave them (FrIDE's own fields), or else taken from text, the
// long form, whose question sentence becomes the question and whose whole
// becomes the details. The question never exceeds AskMaxRunes: the rest
// moves to the details. With no options given, a yes/no or A-or-B
// question gets them (AskOptions).
func ShortAsk(question string, options []string, details, text string) Ask {
	question, details = strings.TrimSpace(question), strings.TrimSpace(details)
	if question == "" {
		body := frideBody(text)
		question = askSentence(body)
		if details == "" && question != body {
			details = body
		}
	}
	if utf8.RuneCountInString(question) > AskMaxRunes {
		if !strings.Contains(details, question) {
			details = strings.TrimSpace(question + "\n\n" + details)
		}
		question = cutAtBoundary(string([]rune(question)[:AskMaxRunes])) + " …"
	}
	var opts []string
	for _, o := range options {
		if o = strings.TrimSpace(o); o != "" {
			opts = append(opts, o)
		}
	}
	if len(opts) == 0 {
		opts = AskOptions(question)
	}
	if opts == nil {
		opts = []string{}
	}
	return Ask{Question: question, Options: opts, Details: details}
}

// askSentence is the question in body: body itself when it is one short
// paragraph, else its last sentence that asks (ends in "?"), else its
// first sentence.
func askSentence(body string) string {
	if utf8.RuneCountInString(body) <= AskMaxRunes && !strings.Contains(body, "\n\n") {
		return body
	}
	if end := strings.LastIndex(body, "?"); end >= 0 {
		return strings.TrimSpace(body[sentenceStart(body[:end]) : end+1])
	}
	first := body
	if i := strings.IndexAny(body, "\n"); i >= 0 {
		first = body[:i]
	}
	if i := strings.Index(first, ". "); i >= 0 {
		first = first[:i+1]
	}
	return strings.TrimSpace(first)
}

// sentenceStart is where the sentence that s ends in begins: after the
// last line break or sentence end (". ", "! ", "? ") in s, past a list
// marker.
func sentenceStart(s string) int {
	start := strings.LastIndex(s, "\n") + 1
	for _, sep := range []string{". ", "! ", "? ", ": "} {
		if i := strings.LastIndex(s, sep); i >= 0 && i+len(sep) > start {
			start = i + len(sep)
		}
	}
	rest := s[start:]
	trimmed := strings.TrimLeft(rest, " \t-*•>")
	return start + len(rest) - len(trimmed)
}

// yesNoStarts begin a question one answers with yes or no.
var yesNoStarts = []string{"should", "shall", "can", "could", "may", "might", "do", "does", "did", "is", "are", "was", "were", "will", "would", "have", "has", "ok", "okay", "want"}

// askLeads begin the first choice of an A-or-B question, and are not part
// of the answer ("Should I merge now or wait?": "Merge now", "Wait").
var askLeads = []string{"should i ", "shall i ", "should we ", "shall we ", "do you want me to ", "do you want to ", "would you like me to ", "would you like to ", "do you prefer ", "would you prefer ", "can i ", "may i ", "do i "}

// AskOptions are the answers to tap for question: its two choices when it
// asks "A or B?", Yes and No when it asks yes or no, else none.
func AskOptions(question string) []string {
	q := strings.TrimSpace(question)
	if !strings.HasSuffix(q, "?") {
		return nil
	}
	q = strings.TrimSpace(strings.TrimSuffix(q, "?"))
	if a, b, ok := strings.Cut(q, " or "); ok && !strings.EqualFold(strings.TrimSpace(b), "not") {
		lower := strings.ToLower(a)
		for _, l := range askLeads {
			if strings.HasPrefix(lower, l) {
				a = a[len(l):]
				break
			}
		}
		a, b = capitalize(strings.Trim(a, " ,")), capitalize(strings.Trim(b, " ,"))
		// More than two choices, or long ones, are no quick answer.
		if a == "" || b == "" || strings.Contains(a, ",") || strings.Contains(b, " or ") ||
			utf8.RuneCountInString(a) > askOptionRunes || utf8.RuneCountInString(b) > askOptionRunes {
			return nil
		}
		return []string{a, b}
	}
	first, _, _ := strings.Cut(strings.ToLower(q), " ")
	for _, w := range yesNoStarts {
		if first == w || first == w+"," {
			return []string{"Yes", "No"}
		}
	}
	return nil
}

// AskDetailsWhere says where a question's details are whole: a chat gets
// the short question only.
const AskDetailsWhere = "Details: the app's Questions tab, or the dashboard's FrIDE page."

// askLines is a as a chat shows it: the question, the answers to tap as a hint,
// and where its details are.
func (a Ask) askLines() string {
	out := a.Question
	if len(a.Options) > 0 {
		out += "\n" + strings.Join(a.Options, " / ")
	}
	if a.Details != "" {
		out += "\n\n" + AskDetailsWhere
	}
	return out
}
