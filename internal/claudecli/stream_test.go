package claudecli

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestExtractAskQuestion(t *testing.T) {
	cases := []struct {
		name, input, want string
	}{
		{"no input", ``, ""},
		{"not JSON", `{"questions":`, ""},
		{"no questions", `{"questions":[]}`, ""},
		{"one question", `{"questions":[{"question":"Which day suits you?"}]}`, "Which day suits you?"},
		{"header in front", `{"questions":[{"header":"Meeting","question":"Which day suits you?"}]}`, "Meeting: Which day suits you?"},
		{"header that repeats the question", `{"questions":[{"header":"Which day?","question":"Which day?"}]}`, "Which day?"},
		{"a paragraph per question", `{"questions":[{"question":"Which day?"},{"header":"Time","question":"Morning or afternoon?"}]}`, "Which day?\n\nTime: Morning or afternoon?"},
		{"only blank questions", `{"questions":[{},{"header":"Time","question":" "}]}`, ""},
		{"blank question left out", `{"questions":[{"question":""},{"header":" ","question":" Which day? "}]}`, "Which day?"},
		{"options numbered", `{"questions":[{"header":"Day","question":"Which day?","options":[{"label":"Monday"},{"label":"Tuesday","description":"the afternoon is free"}]}]}`,
			"Day: Which day?\n1. Monday\n2. Tuesday – the afternoon is free"},
		{"blank options left out", `{"questions":[{"question":"Which day?","options":[{"label":" "},{"description":"no label"},{"label":" Friday "}]}]}`, "Which day?\n1. Friday"},
		{"several to pick", `{"questions":[{"question":"Which topics?","multiSelect":true,"options":[{"label":"Budget"},{"label":"Roadmap"}]}]}`,
			"Which topics?\n1. Budget\n2. Roadmap\n(You can pick more than one.)"},
		{"options of each question", `{"questions":[{"question":"Which day?","options":[{"label":"Monday"},{"label":"Tuesday"}]},{"question":"Where?","options":[{"label":"Office"},{"label":"Online"}]}]}`,
			"Which day?\n1. Monday\n2. Tuesday\n\nWhere?\n1. Office\n2. Online"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := AskQuestion(json.RawMessage(c.input)); got != c.want {
				t.Errorf("AskQuestion(%s) = %q, want %q", c.input, got, c.want)
			}
		})
	}
}

// FuzzExtractAskQuestion: the AskUserQuestion input is the model's. What
// comes out goes to the chat as it is, so it is valid UTF-8, never blank,
// and holds every question that was asked and every option offered.
func FuzzExtractAskQuestion(f *testing.F) {
	for _, s := range []string{
		``, `{"questions":`, `{"questions":[]}`, `null`, `[]`, `{"questions":null}`,
		`{"questions":[{"question":"Which day suits you?"}]}`,
		`{"questions":[{"header":"Meeting","question":"Which day suits you?"}]}`,
		`{"questions":[{"header":"Which day?","question":"Which day?"}]}`,
		`{"questions":[{"question":"Which day?"},{"header":"Time","question":"Morning or afternoon?","options":[{"label":"Morning"}]}]}`,
		`{"questions":[{"question":"caf\u00e9 \ud83d"}]}`,
		`{"questions":[{"header":"Day","question":"Which day?","multiSelect":true,"options":[{"label":"Monday","description":"busy"},{"label":" "},{}]}]}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		got := AskQuestion(raw)
		if !utf8.ValidString(got) {
			t.Errorf("AskQuestion(%s) = %q, not valid UTF-8", raw, got)
		}
		if got != "" && strings.TrimSpace(got) == "" {
			t.Errorf("AskQuestion(%s) = %q, a blank message sent in place of the reply", raw, got)
		}
		var ask askInput
		if err := json.Unmarshal(raw, &ask); err != nil {
			if got != "" {
				t.Errorf("AskQuestion(%s) = %q from input that does not decode", raw, got)
			}
			return
		}
		for _, q := range ask.Questions {
			s := strings.TrimSpace(q.Question)
			if s == "" {
				continue
			}
			if !strings.Contains(got, s) {
				t.Errorf("AskQuestion(%s) = %q, without the question %q", raw, got, s)
			}
			for _, o := range q.Options {
				if l := strings.TrimSpace(o.Label); l != "" && !strings.Contains(got, l) {
					t.Errorf("AskQuestion(%s) = %q, without the option %q", raw, got, l)
				}
			}
		}
	})
}

// FuzzParseStream: the stream is the CLI's, but most of what is in it the
// model wrote. Whatever it holds, a run ends either in an error or with
// something said: a reply, a question sent mid-run, or both, and never
// with an error and a reply. It reports a question exactly when one was
// sent, and what is sent mid-run is never blank. Lines that are not JSON
// objects, like the CLI's own warnings, change nothing.
func FuzzParseStream(f *testing.F) {
	for _, s := range []struct{ stream, junk string }{
		{`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"AskUserQuestion","input":{"questions":[{"header":"Meeting","question":"Which day suits you?"}]}}]}}
{"type":"result","result":"I asked which day suits you."}
`, "Warning: something"},
		{`{"type":"assistant","message":{"content":[{"type":"text","text":"Working on it"}]}}
{"type":"result","subtype":"success","result":"Done."}`, ""},
		{`{"type":"assistant","message":{"content":[{"type":"text","text":"Invalid API key"}]}}
{"type":"result","is_error":true}`, "  "},
		{`{"type":"result","error":"quota"}`, "{"},
		{`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"AskUserQuestion","input":{"questions":[{"question":"Which day?","options":[{"label":"Monday"}]}]}}]}}
{"type":"result","is_error":true,"result":"quota"}`, ""},
		{`{"type":"result","result":""}`, "\r"},
		{`{"type":"assistant","message":null}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"AskUserQuestion","input":"x"}]}}
{"type":"result","result":"a"}
{"type":"result","result":"b"}`, "[]"},
		{"", "plain text"},
		{"{not json\n{\"type\":\"result\",\"result\":\"\xff\"}", "\x00"},
	} {
		f.Add(s.stream, s.junk)
	}
	run := func(stream string) (Result, []string) {
		var sink recordingSink
		res := Parse(strings.NewReader(stream), &sink)
		return res, sink.questions
	}
	f.Fuzz(func(t *testing.T, stream, junk string) {
		res, sent := run(stream)
		if res.Err == nil && res.Text == "" && !res.Asked {
			t.Errorf("result %+v has neither an error nor anything said", res)
		}
		if res.Err != nil && res.Text != "" {
			t.Errorf("result %+v has both an error and a reply", res)
		}
		if res.Asked != (len(sent) > 0) {
			t.Errorf("result %+v, with the questions %q sent", res, sent)
		}
		for _, q := range sent {
			if strings.TrimSpace(q) == "" {
				t.Errorf("sent the blank question %q", q)
			}
		}

		junk = strings.ReplaceAll(junk, "\n", " ")
		if strings.HasPrefix(strings.TrimSpace(junk), "{") {
			junk = "x" + junk
		}
		res2, sent2 := run(junk + "\n" + stream + "\n" + junk)
		if fmt.Sprint(res2) != fmt.Sprint(res) || fmt.Sprint(sent2) != fmt.Sprint(sent) {
			t.Errorf("the line %q around the stream changed the result from %+v, %q to %+v, %q", junk, res, sent, res2, sent2)
		}
	})
}

// partialSink is a recordingSink that hears the text being written.
type partialSink struct {
	recordingSink
	partials []string
}

func (s *partialSink) Partial(text string) { s.partials = append(s.partials, text) }

// TestPartialText: with PartialArg the CLI sends the text as it is
// written, in stream_event lines; a sink that wants it hears each message's
// text so far, starting over at a new message or block, and one that does
// not wants nothing of them, nor does the log name them as unknown.
func TestPartialText(t *testing.T) {
	t.Parallel()
	stream := `{"type":"stream_event","event":{"type":"message_start","message":{"id":"m1"}}}
{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}
{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Ich schaue "}}}
{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"nach."}}}
{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","name":"Read"}}}
{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"a\""}}}
{"type":"assistant","message":{"content":[{"type":"text","text":"Ich schaue nach."},{"type":"tool_use","name":"Read"}]}}
{"type":"stream_event","event":{"type":"message_start","message":{"id":"m2"}}}
{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Es ist sonnig."}}}
{"type":"stream_event","event":{"type":"message_stop"}}
{"type":"assistant","message":{"content":[{"type":"text","text":"Es ist sonnig."}]}}
{"type":"result","subtype":"success","result":"Es ist sonnig."}
`
	var ps partialSink
	res := Parse(strings.NewReader(stream), &ps)
	if res.Err != nil || res.Text != "Es ist sonnig." {
		t.Fatalf("result %+v", res)
	}
	if want := []string{"Ich schaue ", "Ich schaue nach.", "Es ist sonnig."}; !slices.Equal(ps.partials, want) {
		t.Errorf("partials %q", ps.partials)
	}
	for _, sink := range []*recordingSink{&ps.recordingSink, {}} {
		if sink != &ps.recordingSink {
			Parse(strings.NewReader(stream), sink)
		}
		for _, l := range sink.logs {
			if strings.Contains(l, "does not read") {
				t.Errorf("logged %q", l)
			}
		}
	}
}
