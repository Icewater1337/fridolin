package claudecli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Icewater1337/fridolin/internal/audit"
	"github.com/Icewater1337/fridolin/internal/textx"
)

// The Claude CLI, run with --output-format stream-json, prints one JSON
// event per line. These types decode the parts of those events the bridge
// reads: assistant text, tool uses (AskUserQuestion is forwarded to the
// chat) and the final result.

type streamEvent struct {
	Type    string     `json:"type"`
	Subtype string     `json:"subtype"`
	IsError bool       `json:"is_error"`
	Message *streamMsg `json:"message"`
	Result  string     `json:"result"`
	Error   string     `json:"error"`
	// The result's cost: total_cost_usd and usage (Claude), or the
	// usage of Codex's turn.completed.
	TotalCostUSD float64      `json:"total_cost_usd"`
	Usage        *streamUsage `json:"usage"`
	// Event is a stream_event's, which a run with PartialArg sends: a
	// message starting, or a delta of the text it writes.
	Event *struct {
		Type  string `json:"type"`
		Delta *struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"delta"`
	} `json:"event"`
}

// PartialArg makes the CLI stream what the model writes as it writes it
// (stream_event), which the parser tells a PartialSink.
const PartialArg = "--include-partial-messages"

// PartialSink is a StreamSink that hears the text of the message the
// model is writing, each time it grows; a new message, or a new block of
// one, starts over.
type PartialSink interface {
	Partial(text string)
}

type streamUsage struct {
	InputTokens   int64 `json:"input_tokens"`
	OutputTokens  int64 `json:"output_tokens"`
	CacheCreation int64 `json:"cache_creation_input_tokens"`
	CacheRead     int64 `json:"cache_read_input_tokens"`
}

type streamMsg struct {
	Content []streamContent `json:"content"`
}

type streamContent struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
	// ID names a tool_use; a tool_result carries it as ToolUseID.
	ID        string          `json:"id"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
	// Failed is set by the Codex adapter on a tool_use whose item failed:
	// what it failed with.
	Failed string `json:"-"`
}

// toolResultText is the text of a tool_result's content, a string or a
// list of text blocks.
func toolResultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []streamContent
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		parts = append(parts, b.Text)
	}
	return strings.Join(parts, "\n")
}

type askInput struct {
	Questions []askQuestion `json:"questions"`
}

type askQuestion struct {
	Question    string      `json:"question"`
	Header      string      `json:"header"`
	Options     []askOption `json:"options"`
	MultiSelect bool        `json:"multiSelect"`
}

type askOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

// AskQuestion turns an AskUserQuestion input into the message the
// chat gets: each question with its header and its options numbered, so
// that a reply can name one. Nobody answers the tool call in a -p run; the
// answer arrives as the chat's next message. A question that is blank is
// left out, and so is a blank option: an empty message, or an empty
// choice, asks nothing.
func AskQuestion(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var ask askInput
	if err := json.Unmarshal(raw, &ask); err != nil {
		return ""
	}
	var parts []string
	for _, q := range ask.Questions {
		text, header := strings.TrimSpace(q.Question), strings.TrimSpace(q.Header)
		if text == "" {
			continue
		}
		if header != "" && header != text {
			text = header + ": " + text
		}
		n := 0
		for _, o := range q.Options {
			label, desc := strings.TrimSpace(o.Label), strings.TrimSpace(o.Description)
			if label == "" {
				continue
			}
			n++
			text += fmt.Sprintf("\n%d. %s", n, label)
			if desc != "" {
				text += " – " + desc
			}
		}
		if n > 1 && q.MultiSelect {
			text += "\n(You can pick more than one.)"
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n\n")
}

// StreamSink is what Parse tells about a run's output while it reads
// it: the lines of the brain's activity log, the questions the model asks,
// and the result as soon as it is in.
type StreamSink interface {
	// Log takes one line of the activity log.
	Log(line string)
	// Question takes a question the model asked with AskUserQuestion, as
	// the chat would get it, and reports whether it is on its way: only
	// then does the run count as one that asked.
	Question(text string) bool
	// Result takes the run's result once its event is in, an error result
	// too. The output may go on after it: a command the run left in the
	// background can hold it open.
	Result(res Result)
}

// MaxStreamLine is the longest line of the CLI's output the parser reads.
// An event is far shorter, unless it carries a tool's large result, a file
// read whole say: such a line is skipped, and the run goes on to its
// result.
const MaxStreamLine = 4 << 20

// Parse reads the stream-json output of one run of the Claude CLI and
// returns the run's outcome, telling sink what it finds on the way. It does
// nothing else: writing the activity log and sending a question to the chat
// are for the sink to do (see Brain.readStream), so that the parser can be
// run on a recorded stream alone.
func Parse(r io.Reader, sink StreamSink) Result {
	return ParseProvider(r, sink, ProviderClaude)
}

// ParseProvider shares line limits and terminal-result handling across the
// providers; codexStream and antigravityStream translate theirs into the
// common events.
func ParseProvider(r io.Reader, sink StreamSink, provider string) Result {
	in := bufio.NewReaderSize(r, 64<<10)
	p := streamParser{sink: sink, provider: provider}
	var buf []byte
	for {
		line, size, err := readStreamLine(in, buf)
		buf = line
		switch {
		case size > MaxStreamLine:
			sink.Log(fmt.Sprintf("⚠️ Skipped a line of %d bytes, longer than the %d MiB the bridge reads", size, MaxStreamLine>>20))
		case p.done:
			// A result is the run's last word. What comes after it
			// is read all the same, to the end: a CLI left with output
			// nobody reads would block writing it.
		default:
			p.event(line)
		}
		switch {
		case p.done && err != nil, err == io.EOF:
			return p.outcome()
		case errors.Is(err, os.ErrClosed):
			return Result{Err: ErrInterrupted}
		case err != nil:
			return Result{Err: fmt.Errorf("reading %s output: %w", AgentName(provider), err)}
		}
	}
}

// readStreamLine reads the next line of r into buf, without its newline,
// and returns it and its length. A line longer than MaxStreamLine is read
// to its end, but not kept: size is more than MaxStreamLine then, and line
// is only the buffer to reuse. err is io.EOF after the last line, which may
// lack a newline, or what r failed with.
func readStreamLine(r *bufio.Reader, buf []byte) (line []byte, size int, err error) {
	line = buf[:0]
	for {
		var chunk []byte
		chunk, err = r.ReadSlice('\n')
		size += len(chunk)
		if size <= MaxStreamLine+1 { // +1 for the newline
			line = append(line, chunk...)
		}
		if err != bufio.ErrBufferFull {
			break
		}
	}
	if err == nil { // it ends in a newline
		size--
		if size <= MaxStreamLine {
			line = line[:size]
		}
	}
	return line, size, err
}

// streamParser is what Parse knows of a run so far.
type streamParser struct {
	provider string
	codex    codexStream
	agy      antigravityStream
	sink     StreamSink
	done     bool                // the first result arrived
	result   string              // the first result's
	lastText string              // the last text the model wrote
	partial  strings.Builder     // the text of the message being written
	asked    bool                // a question went out
	err      error               // the run's error result
	usage    Usage               // what the result says the run cost
	unknown  map[string]bool     // the event types logged as unknown
	toolIDs  map[string]string   // tool_use id -> tool name
	tools    map[string]ToolStat // calls and failures by tool
	lastFail string              // the last tool that failed
}

// toolFailed counts a failure of tool and logs it: its first line of
// error text, scrubbed, since tool output can hold secrets.
func (p *streamParser) toolFailed(tool, text string) {
	if tool == "AskUserQuestion" {
		return // a -p run always answers it with an error: that is no failure
	}
	st := p.tools[tool]
	st.Failures++
	p.tools[tool], p.lastFail = st, tool
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	msg := "⚠️ Tool failed: " + tool
	if line != "" {
		msg += ": " + textx.Truncate(audit.Scrub(line), 200)
	}
	p.sink.Log(msg)
}

// event handles one line of the output. Lines that are no JSON object,
// warnings the CLI prints say, are left out.
func (p *streamParser) event(line []byte) {
	line = bytes.TrimSpace(line)
	if !bytes.HasPrefix(line, []byte("{")) {
		return
	}
	var event streamEvent
	switch p.provider {
	case ProviderCodex:
		event = p.codex.event(line)
		if event.Type == "" {
			return // Codex progress, retries, and malformed JSON carry no common event.
		}
	case ProviderAntigravity:
		event = p.agy.event(line)
		if event.Type == "" {
			return // text deltas, steps of other kinds, events agy may add
		}
	default:
		if err := json.Unmarshal(line, &event); err != nil {
			return
		}
	}

	switch event.Type {
	case "assistant":
		if event.Message == nil {
			return
		}
		for _, content := range event.Message.Content {
			switch content.Type {
			case "text":
				if content.Text != "" {
					p.lastText = content.Text
					p.sink.Log("💬 " + textx.Truncate(content.Text, 2000))
				}
			case "tool_use":
				p.sink.Log("🔧 Tool: " + content.Name)
				if p.tools == nil {
					p.tools, p.toolIDs = map[string]ToolStat{}, map[string]string{}
				}
				st := p.tools[content.Name]
				st.Calls++
				p.tools[content.Name] = st
				if content.ID != "" {
					p.toolIDs[content.ID] = content.Name
				}
				if content.Failed != "" {
					p.toolFailed(content.Name, content.Failed)
				}
				if content.Name == "AskUserQuestion" {
					// Only a question on its way counts as asked.
					if question := AskQuestion(content.Input); question != "" && p.sink.Question(question) {
						p.asked = true
					}
				}
			}
		}

	case "result":
		p.done = true
		p.usage.CostUSD = event.TotalCostUSD
		if u := event.Usage; u != nil {
			// Codex counts its cached tokens among the input already.
			p.usage.InputTokens = u.InputTokens + u.CacheCreation + u.CacheRead
			p.usage.OutputTokens = u.OutputTokens
		}
		if event.IsError || event.Error != "" {
			errMsg := event.Error
			if errMsg == "" {
				errMsg = event.Result
			}
			if errMsg == "" {
				// The CLI reports some failures (authentication, quota) only
				// as its last message.
				errMsg = textx.Truncate(p.lastText, 300)
			}
			if errMsg == "" {
				errMsg = "(" + AgentName(p.provider) + " exited with an error but no message)"
			}
			p.sink.Log("❌ Error: " + errMsg)
			p.err = &Error{Message: errMsg, Provider: p.provider}
			p.sink.Result(p.outcome())
			return
		}
		p.result = event.Result
		if p.result == "" && p.lastText != "" && !p.asked && p.provider != ProviderCodex {
			// Claude's result carries only the model's last message, which
			// is empty when it wrote its answer and then only called tools:
			// the answer is the last text it wrote. Antigravity's response
			// is taken the same way. (Codex's result is its final answer,
			// never its commentary.)
			p.result = p.lastText
			p.sink.Log("(the result carried no text: the answer is the last text the run wrote)")
		}
		p.sink.Log("✅ Result: " + textx.Truncate(p.result, 2000))
		p.sink.Result(p.outcome())

	case "user":
		// Tool results: only a failed one is logged and counted.
		if event.Message != nil {
			for _, c := range event.Message.Content {
				if c.Type == "tool_result" && c.IsError {
					name := p.toolIDs[c.ToolUseID]
					if name == "" {
						name = "unknown"
					}
					if p.tools == nil {
						p.tools = map[string]ToolStat{}
					}
					p.toolFailed(name, toolResultText(c.Content))
				}
			}
		}

	case "stream_event":
		// What the model writes as it writes it; the whole message still
		// comes as an assistant event.
		ps, ok := p.sink.(PartialSink)
		if !ok || event.Event == nil {
			return
		}
		switch e := event.Event; {
		case e.Type == "message_start", e.Type == "content_block_start":
			// The answer is the last text block (lastText): each starts over.
			p.partial.Reset()
		case e.Type == "content_block_delta" && e.Delta != nil && e.Delta.Type == "text_delta" && e.Delta.Text != "":
			if p.partial.Len() > MaxStreamLine {
				return
			}
			p.partial.WriteString(e.Delta.Text)
			ps.Partial(p.partial.String())
		}

	case "system":
		// The CLI's own notes (its settings, a compaction): nothing the
		// run says.

	default:
		// A kind of event the bridge does not know, from a newer CLI say.
		// The log names it once a run, so that a change in what the CLI
		// sends shows.
		if !p.unknown[event.Type] {
			if p.unknown == nil {
				p.unknown = map[string]bool{}
			}
			p.unknown[event.Type] = true
			p.sink.Log(fmt.Sprintf("❔ Event of a type the bridge does not read: %q", textx.Truncate(event.Type, 100)))
		}
	}
}

// outcome is the run's outcome once its output ended.
func (p *streamParser) outcome() Result {
	if p.err != nil {
		return Result{Err: p.err, Asked: p.asked, Usage: p.usage, LastText: p.lastText, Tools: p.tools, LastFailedTool: p.lastFail}
	}
	// A -p run is stateless and nobody answers its AskUserQuestion, so the
	// model goes on after asking, often to an answer of its own ("I booked
	// Monday"), which the chat must get too. A run that only asked has said
	// what it had to say.
	if p.result == "" && !p.asked {
		if p.provider == ProviderCodex && p.codex.err != "" {
			return Result{Err: &Error{Message: p.codex.err, Provider: p.provider}}
		}
		return Result{Err: ErrNoResult}
	}
	return Result{Text: p.result, Asked: p.asked, Usage: p.usage, Tools: p.tools, LastFailedTool: p.lastFail}
}
