package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"strings"
	"time"

	brainruntime "github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/fsx"
	"github.com/Icewater1337/fridolin/internal/mcp"
	"github.com/Icewater1337/fridolin/internal/mcp/tools"
	"github.com/Icewater1337/fridolin/internal/people"
	prompttext "github.com/Icewater1337/fridolin/internal/prompt"
)

// Facts about people (internal/people, docs/BRAINS.md "Facts about
// people"): the bridge, not the brain, says who said a fact. A run writes
// one with remember_person, which tags it with the run's source; and a run
// that does not answer the owner has what it did to memories/people
// directly reconciled by the trust order when it ends (peopleGuard).

// peopleDir is the folder of a brain's people files.
const peopleDir = "memories/people"

// maxPeopleFiles bounds the files a guard keeps of a run's start.
const maxPeopleFiles = 500

// runSourceOf is the tag of what run c says about the person whose
// WhatsApp ID is subject ("" for one the file does not pin): the owner in
// their own direct chat, the person themselves, someone else, or, with no
// person behind the run (a schedule, a delegated task), a guess.
func runSourceOf(c runInfo, cfg *config.Settings, subject string, now time.Time) people.Tag {
	t := people.Tag{Source: people.Inferred, On: now.Format(time.DateOnly)}
	sender := chat.IdentityKey(c.Message.Sender)
	switch {
	case errandByOwner(c, cfg):
		t.Source, t.By = people.Owner, sender
	case sender == "":
	case subject != "" && sender == subject:
		t.Source, t.By = people.Self, sender
	default:
		t.Source, t.By = people.Other, sender
	}
	return t
}

// peopleGuard is a people folder as a run found it.
type peopleGuard struct {
	dir   string
	run   runInfo
	files map[string][]byte
}

// beginPeopleGuard keeps the people files of the run spec, unless the run
// answers the owner, who may change anything.
func (b *App) beginPeopleGuard(spec brainruntime.RunSpec) *peopleGuard {
	run := runInfoFor(spec.ID, spec.Message)
	if spec.Dir == "" || errandByOwner(run, b.cfgs.Get()) {
		return nil
	}
	b.peopleMu.Lock()
	defer b.peopleMu.Unlock()
	files, err := readPeopleFiles(spec.Dir)
	if err != nil {
		log.Printf("brain %s: not guarding memories/people in this run: %v", spec.ID, err)
		return nil
	}
	g := &peopleGuard{dir: spec.Dir, run: run, files: files}
	if b.peopleGuards == nil {
		b.peopleGuards = map[*peopleGuard]bool{}
	}
	b.peopleGuards[g] = true
	return g
}

// peopleWritten replays what remember_person did to the people file name
// of the brain folder dir on the start of every guard open on it, so that
// what the bridge wrote for anyone during a run keeps its tag when the run
// ends (#1058), and what it replaced or forgot stays gone even where the
// run had already changed that line (#1067). The caller holds peopleMu.
func (b *App) peopleWritten(dir, name string, replay func([]byte) []byte) {
	for g := range b.peopleGuards {
		if g.dir == dir {
			g.files[name] = replay(g.files[name])
		}
	}
}

// endPeopleGuard reconciles what the run did to the people files.
// shortcut: what an owner's run of the same brain does with its own file
// tools, not remember_person, while this one goes on is not recorded: a
// line it adds takes this run's tag, one it removes may come back; record
// those writes too if that matters.
func (b *App) endPeopleGuard(g *peopleGuard) {
	if g == nil {
		return
	}
	b.peopleMu.Lock()
	defer b.peopleMu.Unlock()
	delete(b.peopleGuards, g)
	now, err := readPeopleFiles(g.dir)
	if err != nil {
		log.Printf("brain %s: could not check memories/people after the run: %v", g.run.Brain, err)
		return
	}
	root, err := os.OpenRoot(g.dir)
	if err != nil {
		log.Printf("brain %s: could not check memories/people after the run: %v", g.run.Brain, err)
		return
	}
	defer root.Close()
	cfg := b.cfgs.Get()
	names := map[string]bool{}
	for n := range g.files {
		names[n] = true
	}
	for n := range now {
		names[n] = true
	}
	for name := range names {
		before, after := g.files[name], now[name]
		var want []byte
		if name == path.Base(prompttext.IdentityMapPath) {
			want = people.GuardMap(before, after, identityRow)
		} else {
			subject := people.Person(before)
			if len(before) == 0 {
				subject = people.Person(after)
			}
			want = people.Guard(before, after, runSourceOf(g.run, cfg, subject, time.Now()))
		}
		if want == nil || bytes.Equal(want, after) {
			continue
		}
		if err := fsx.WriteInRoot(root, path.Join(peopleDir, name), bytes.NewReader(want), 0o600); err != nil {
			log.Printf("brain %s: could not restore %s/%s: %v", g.run.Brain, peopleDir, name, err)
			continue
		}
		log.Printf("brain %s: kept the trust order in %s/%s after a run for %s", g.run.Brain, peopleDir, name, g.run.Chat)
	}
}

// identityRow is the ID a row of the identity map is for, "" for a line
// that is no contact.
func identityRow(row string) string {
	ids := prompttext.ParseIdentityMap([]byte(row))
	for id := range ids {
		return id
	}
	return ""
}

// readPeopleFiles reads the markdown files of memories/people in the brain
// folder dir, by name; none when there is no such folder. It follows no
// symlink: a folder or file that is one is left out, at both ends of a run.
func readPeopleFiles(dir string) (map[string][]byte, error) {
	files := map[string][]byte{}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	for _, p := range []string{"memories", peopleDir} {
		st, err := root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		if !st.IsDir() {
			return files, nil
		}
	}
	f, err := root.Open(peopleDir)
	if err != nil {
		return nil, err
	}
	// A snapshot that missed a file would make its lines look new at the
	// run's end, and retag them: any error stops the guard instead.
	entries, err := f.ReadDir(maxPeopleFiles + 1)
	f.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > maxPeopleFiles {
		return nil, fmt.Errorf("more than %d files in %s", maxPeopleFiles, peopleDir)
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		data, err := fsx.ReadBrainFileRoot(root, path.Join(peopleDir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		files[e.Name()] = data
	}
	return files, nil
}

func describeRememberPerson(mcpCaller) mcp.Tool {
	return mcp.Tool{
		Description: "Write down, or forget, a fact about a person, in memories/people/<their name>.md. " +
			"Name the person by their WhatsApp number or JID, as the chat history shows it, never by a display name: the file is found through the identity map, and a file another number's is refused. " +
			"The bridge tags the fact with who said it, from the message you answer: the owner in their own chat, the person themselves, or someone else; set guess when it is only your inference. " +
			"A less trusted source never overwrites or removes what a more trusted one said: when they disagree both stay, the new one marked as a conflict, which you tell the owner about. " +
			"Use this rather than editing a people file yourself; outside the owner's own chat, the bridge reconciles such edits after the run anyway.",
		InputSchema: tools.Schema(map[string]any{
			"person": tools.Str("Their WhatsApp number (with country code) or JID."),
			"key":    tools.Str("What the fact is about, short: birthday, job, partner."),
			"value":  tools.Str("The fact, one line."),
			"forget": map[string]any{"type": "boolean", "description": "Remove the facts under key instead (value is ignored); only those your source may remove go."},
			"guess":  map[string]any{"type": "boolean", "description": "It is your own inference, not something someone said."},
		}, "person", "key"),
	}
}

func (b *App) callRememberPerson(_ context.Context, c mcpCaller, raw json.RawMessage) (*mcp.CallResult, error) {
	var args struct {
		Person, Key, Value string
		Forget, Guess      bool
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return mcp.ErrorResult(`the arguments are {"person": "<number or JID>", "key": "…", "value": "…"}: ` + err.Error()), nil
	}
	id := chat.IdentityKey(strings.TrimSpace(args.Person))
	if id == "" || strings.ContainsAny(id, " \t<>|") {
		return mcp.ErrorResult(fmt.Sprintf("%q is no WhatsApp number or JID", args.Person)), nil
	}
	br := b.brainMgr.Get(c.run.Brain)
	if br == nil {
		return mcp.ErrorResult(fmt.Sprintf("brain %q is not running", c.run.Brain)), nil
	}
	b.peopleMu.Lock()
	defer b.peopleMu.Unlock()
	root, err := os.OpenRoot(br.Dir())
	if err != nil {
		return nil, err
	}
	defer root.Close()
	idMap, err := fsx.ReadBrainFileRoot(root, prompttext.IdentityMapPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return mcp.ErrorResult("reading the identity map: " + err.Error()), nil
	}
	name := prompttext.ParseIdentityMap(idMap)[id]
	file := people.FileName(name)
	if file == "" {
		file = people.FileName(id)
	}
	rel := path.Join(peopleDir, file)
	data, err := fsx.ReadBrainFileRoot(root, rel)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return mcp.ErrorResult(rel + ": " + err.Error()), nil
	}
	cfg := b.cfgs.Get()
	owner := errandByOwner(c.run, cfg)
	pin := people.Person(data)
	switch {
	case pin != "" && pin != id:
		return mcp.ErrorResult(fmt.Sprintf("%s is about another WhatsApp ID; give %s a name of their own in the identity map first", rel, id)), nil
	}
	// pinned is a file as the owner pins it when it was written before tags.
	pinned := func(data []byte) []byte {
		if people.Person(data) == "" && len(data) > 0 && owner {
			return append([]byte(people.PersonLine(id)+"\n"), data...)
		}
		return data
	}
	data = pinned(data)
	subject := id
	if pin == "" && len(data) > 0 && !owner {
		subject = "" // a file nobody pinned yet: nobody speaks for themselves in it
	}
	t := runSourceOf(c.run, cfg, subject, time.Now())
	if args.Guess {
		t.Source = people.Inferred
	}
	var out []byte
	var msg string
	var replay func([]byte) []byte // the same write on a guard's start
	changed := true
	if args.Forget {
		var removed, kept int
		out, removed, kept = people.Forget(data, args.Key, t)
		msg = fmt.Sprintf("Removed %d fact(s) under %q from %s.", removed, args.Key, rel)
		if kept > 0 {
			msg += fmt.Sprintf(" Kept %d that a more trusted source said: only they or the owner can change those.", kept)
		}
		changed = removed > 0
		replay = func(snap []byte) []byte {
			snap, _, _ = people.Forget(pinned(snap), args.Key, t)
			return snap
		}
	} else {
		f := people.Fact{Key: args.Key, Value: args.Value, Tag: t}
		var o people.Outcome
		out, o, err = people.Remember(data, id, f)
		if err != nil {
			return mcp.ErrorResult(err.Error()), nil
		}
		msg = fmt.Sprintf("%s: %s, as said by %s.", rel, o, t.Source)
		switch o {
		case people.Unchanged:
			changed = false
		case people.Conflict:
			msg += " A more trusted source says otherwise: both are kept and marked; tell the owner, who settles it."
		case people.Added, people.Replaced:
		}
		replay = func(snap []byte) []byte {
			moved, _, err := people.Remember(pinned(snap), id, f)
			if err != nil { // f passed Check above: cannot happen
				return snap
			}
			return moved
		}
	}
	if changed {
		if err := fsx.WriteInRoot(root, rel, bytes.NewReader(out), 0o600); err != nil {
			return nil, err
		}
	}
	// Also when the file had nothing to change: a guarded run may have
	// removed the line already, and must not bring it back at its end (#1067).
	b.peopleWritten(br.Dir(), file, replay)
	return mcp.TextResult(msg), nil
}
