package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/apperr"
	brainruntime "github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/history"
	"github.com/Icewater1337/fridolin/internal/httpapi"
	mediafiles "github.com/Icewater1337/fridolin/internal/media"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
	"github.com/Icewater1337/fridolin/internal/store"
	"github.com/Icewater1337/fridolin/internal/wiki"
)

// The Fridolin app (docs/APP.md): the owner's DM, written from the app as
// from WhatsApp, and the questions runs ask.

func (b *App) newAppAPI() *httpapi.AppAPI {
	return &httpapi.AppAPI{Chat: b.appChat, Say: b.appSay, Voice: b.appVoice, Attach: b.appAttach, SayFiles: b.appSayFiles, Media: b.appMedia, Questions: b.appQuestions, Answer: b.appAnswer, PushKey: b.appPushKey, Subscribe: b.appSubscribe, Updates: b.appUpdates, ReadUpdates: b.appReadUpdates}
}

// frideAskPrefix starts the id of a FrIDE thread's question in the app.
const frideAskPrefix = "fride:"

// appOwner is the owner's DM chat and number, or an error the app shows
// when allowed_numbers names nobody.
func (b *App) appOwner() (jid, number string, err error) {
	jid = ownerChat(b.cfgs.Get())
	if jid == "" {
		return "", "", apperr.New(apperr.Precondition, "no owner yet: add your number under Chats → Allowed numbers")
	}
	return jid, chat.NormalizeJID(jid), nil
}

// appChat answers GET /api/app/chat.
func (b *App) appChat(ctx context.Context, limit int) (httpapi.AppChat, error) {
	out := httpapi.AppChat{Lines: []httpapi.AppChatLine{}, Asks: []httpapi.AppQuestion{}}
	jid, _, err := b.appOwner()
	if err != nil {
		return out, err
	}
	if br := b.brainMgr.DMBrain(); br != nil {
		out.Brain, out.BrainName = br.ID(), br.Name()
		snap := br.Snapshot()
		out.Working = snap.Running != nil && snap.Running.Chat == jid
		for _, q := range snap.Queue {
			out.Working = out.Working || q.Chat == jid
		}
		for _, e := range br.Backlog(jid, limit) {
			if l, ok := b.appLine(e); ok {
				out.Lines = append(out.Lines, l)
			}
		}
	}
	pending, _, err := b.store.Approvals(ctx, 100)
	if err != nil {
		return out, err
	}
	for _, a := range pending {
		if b.inOwnerChat(a) {
			out.Asks = append(out.Asks, appAsk(a))
		}
	}
	return out, nil
}

// appLine is history entry e as the app shows it; false for the lines
// that are no message (events, resets).
func (b *App) appLine(e history.Entry) (httpapi.AppChatLine, bool) {
	text, files := appText(e.Text)
	l := httpapi.AppChatLine{At: e.TS, Text: text, Files: files}
	switch {
	case e.Update:
		return l, false // the Updates tab has it
	case e.Type == history.In && b.isOwner(e.From):
		l.Who = "owner"
	case e.Type == history.Out && e.Via == "":
		l.Who = "brain"
		l.Doc = wiki.Render([]byte(l.Text), "", nil).Body
	case e.Type == history.In || e.Type == history.Out:
		l.Who = "other"
	default:
		return l, false
	}
	return l, true
}

// appText splits a history line's text (chat.HistoryText) into the text
// and its attachments, by name only: their paths are the bridge's.
func appText(text string) (string, []httpapi.AppFile) {
	var keep []string
	var files []httpapi.AppFile
	for _, l := range strings.Split(text, "\n") {
		p, ok := strings.CutPrefix(l, "[attachment: ")
		if !ok || !strings.HasSuffix(p, "]") {
			keep = append(keep, l)
			continue
		}
		p = strings.TrimSuffix(p, "]")
		_, image := httpapi.ImageTypes[strings.ToLower(filepath.Ext(p))]
		files = append(files, httpapi.AppFile{Name: filepath.Base(p), Voice: isAudio(p), Image: image})
	}
	return strings.Join(keep, "\n"), files
}

func isAudio(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".ogg", ".opus", ".oga", ".m4a", ".mp3", ".wav", ".webm", ".aac":
		return true
	}
	return false
}

// appInbound hands text and media to the pipeline as the owner's DM, as
// a WhatsApp message comes in: commands, routing, the OTP guard and the
// debouncer apply.
func (b *App) appInbound(text string, media []string) error {
	jid, number, err := b.appOwner()
	if err != nil {
		return err
	}
	m := brainruntime.Inbound{Inbound: chat.Inbound{JID: jid, Sender: number, Text: text, Media: media, Source: chat.SourceApp, At: time.Now()}}
	go b.handleInbound(context.Background(), m)
	return nil
}

// appSay answers POST /api/app/chat.
func (b *App) appSay(_ context.Context, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return apperr.New(apperr.Invalid, "nothing to send")
	}
	return b.appInbound(text, nil)
}

// voiceExts are the recordings the app sends, by media type, and the
// name the transcription skill knows them by.
var voiceExts = map[string]string{"audio/webm": ".webm", "audio/ogg": ".ogg", "audio/mp4": ".m4a", "audio/mpeg": ".mp3", "audio/wav": ".wav"}

// appVoice answers POST /api/app/voice: the recording goes into the media
// folder's incoming folder, as a WhatsApp voice note does, and the brain
// that takes the message transcribes it.
func (b *App) appVoice(ctx context.Context, contentType string, body io.Reader) error {
	mt, _, _ := mime.ParseMediaType(contentType)
	ext, ok := voiceExts[mt]
	if !ok {
		return apperr.New(apperr.Invalid, "not a recording the bridge takes: "+contentType)
	}
	cfg := b.cfgs.Get()
	if _, _, err := b.appOwner(); err != nil {
		return err
	}
	in := mediaInboxAt(filepath.Join(cfg.MediaDir, mediafiles.IncomingDir))
	name := "voice-" + time.Now().Format("20060102-150405") + ext
	path, err := in.Save(ctx, "voice message", name, 0, int64(cfg.MaxMediaMB)<<20, func(_ context.Context, f mediafiles.File) error {
		_, err := io.Copy(f, body)
		return err
	})
	if errors.Is(err, mediafiles.ErrTooLarge) {
		return apperr.New(apperr.TooLarge, err.Error())
	}
	// The voice route caps the body at 16 MiB (httpapi's maxVoiceBytes).
	if mb := (*http.MaxBytesError)(nil); errors.As(err, &mb) {
		return apperr.New(apperr.TooLarge, "the recording is too long: the app takes at most 16 MiB")
	}
	if err != nil {
		return err
	}
	return b.appInbound("", []string{path})
}

// appAttach answers one file of POST /api/app/attach: it is saved as a
// WhatsApp attachment is, into the incoming folder under a sanitized name
// and held to max_media_mb. The file's bytes are never logged.
func (b *App) appAttach(ctx context.Context, name string, body io.Reader) (string, error) {
	cfg := b.cfgs.Get()
	if _, _, err := b.appOwner(); err != nil {
		return "", err
	}
	in := mediaInboxAt(filepath.Join(cfg.MediaDir, mediafiles.IncomingDir))
	path, err := in.Save(ctx, "attachment", name, 0, int64(cfg.MaxMediaMB)<<20, func(_ context.Context, f mediafiles.File) error {
		_, err := io.Copy(f, body)
		return err
	})
	if errors.Is(err, mediafiles.ErrTooLarge) {
		return "", apperr.New(apperr.TooLarge, fmt.Sprintf("the file is over the limit of %d MB", cfg.MaxMediaMB))
	}
	return path, err
}

// appSayFiles hands the saved attachments, with the caption, to the DM
// as one message, like WhatsApp media with a caption.
func (b *App) appSayFiles(_ context.Context, text string, paths []string) error {
	return b.appInbound(strings.TrimSpace(text), paths)
}

// appMedia answers GET /api/app/media/{name}: a regular file by its bare
// name in the DM brain's inbox (where a message's files move once the
// brain takes it) or still in the incoming folder; nothing else, so no
// separators, no links, no other brain's files.
func (b *App) appMedia(_ context.Context, name string) (*os.File, error) {
	notFound := apperr.New(apperr.NotFound, "no such file")
	br := b.brainMgr.DMBrain()
	if br == nil || name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return nil, notFound
	}
	media := b.cfgs.Get().MediaDir
	for _, dir := range []string{filepath.Join(media, br.ID()), filepath.Join(media, mediafiles.IncomingDir)} {
		p := filepath.Join(dir, name)
		if st, err := os.Lstat(p); err == nil && st.Mode().IsRegular() {
			return os.Open(p)
		}
	}
	return nil, notFound
}

// inOwnerChat reports whether a was asked in the owner's DM, by a run
// that answers the owner there: the chat shows it, the Questions tab
// does not.
func (b *App) inOwnerChat(a store.Approval) bool {
	return strings.HasSuffix(a.Thread, "@s.whatsapp.net") && b.isOwner(a.Thread)
}

// appAsk is approval a as the app shows it.
func appAsk(a store.Approval) httpapi.AppQuestion {
	ask := outboundmsg.ShortAsk(a.Action, a.Options, a.Details, "")
	if a.Kind != questionKind {
		ask.Options = []string{} // an approval's answers are approve and deny
	}
	q := httpapi.AppQuestion{ID: a.ID, Kind: a.Kind, Source: askSource(a), Brain: a.Brain, Text: ask.Question, Details: ask.Details, Context: ask.Details,
		Options: ask.Options, Risk: a.Risk, Status: a.Status, Answer: a.Answer, Asked: a.CreatedAt, Decided: a.DecidedAt}
	if a.Status == store.ApprovalPending && !a.ExpiresAt.IsZero() {
		exp := a.ExpiresAt
		q.Expires = &exp
	}
	return q
}

// askSource says in a few words which run asked a.
func askSource(a store.Approval) string {
	switch {
	case a.Notify == housekeepingNotify:
		return "housekeeping"
	case a.Notify == diskNotify:
		return "disk space"
	case chat.IsScheduleChat(a.Thread):
		return "scheduled agent " + strings.TrimPrefix(a.Thread, chat.ScheduleChatPrefix)
	case chat.IsDelegateChat(a.Thread):
		return "delegated task of " + a.Brain
	case chat.IsGroupJID(a.Thread):
		return "group chat of " + a.Brain
	case a.Brain != "":
		return "brain " + a.Brain
	}
	return "Fridolin"
}

// appQuestionsShown is how many settled questions the app lists.
const appQuestionsShown = 30

// appQuestions answers GET /api/app/questions: the asks of runs that are
// not the owner's DM, and the FrIDE threads that wait for a reply.
func (b *App) appQuestions(ctx context.Context) (httpapi.AppQuestions, error) {
	out := httpapi.AppQuestions{Open: []httpapi.AppQuestion{}, Answered: []httpapi.AppQuestion{}}
	b.sweepApprovals(ctx)
	pending, decided, err := b.store.Approvals(ctx, 100)
	if err != nil {
		return out, err
	}
	for _, a := range pending {
		if !b.inOwnerChat(a) {
			out.Open = append(out.Open, appAsk(a))
		}
	}
	for _, a := range decided {
		if !b.inOwnerChat(a) && len(out.Answered) < appQuestionsShown {
			out.Answered = append(out.Answered, appAsk(a))
		}
	}
	threads, err := b.store.FrideThreads(ctx, store.FrideSent)
	if err != nil {
		return out, err
	}
	for _, t := range threads {
		// A scheduled agent's thread is answered by the agent itself.
		if t.FrideStatus != "needs_reply" || chat.IsScheduleChat(t.Chat) {
			continue
		}
		// The card is FrIDE's question, short; never the task's brief,
		// which the owner wrote (FrIDE #377).
		q := httpapi.AppQuestion{ID: frideAskPrefix + strconv.FormatInt(t.ID, 10), Kind: "fride", Source: fmt.Sprintf("FrIDE #%d", t.ID),
			Brain: t.Brain, Text: "FrIDE waits for your reply.", Options: []string{}, Status: store.ApprovalPending, Asked: t.UpdatedAt}
		news, err := b.store.FrideNews(ctx, t.ID)
		if err != nil {
			return out, err
		}
		// FrIDE's latest message is the question, also when relay kept it
		// as progress (no "?" in it): the placeholder only without one.
		// Once the owner answered it, the card is gone until FrIDE says
		// more.
		n, answered := frideAsked(news)
		if answered {
			continue // the brain has the owner's answer
		}
		if n != nil {
			ask := outboundmsg.ShortAsk(n.Question, n.Options, n.Details, n.Text)
			q.Text, q.Options, q.Details, q.Context, q.Asked = ask.Question, ask.Options, ask.Details, ask.Details, n.At
		}
		out.Open = append(out.Open, q)
	}
	return out, nil
}

// frideAsked is the latest of a FrIDE thread's news that the owner can
// answer, nil without one, and whether they answered it (store.FrideAnswer).
func frideAsked(news []store.FrideNewsItem) (ask *store.FrideNewsItem, answered bool) {
	for i, n := range news {
		switch {
		case n.Kind == store.FrideAnswer:
			answered = true
		case (n.Kind == nodeproto.FrideQuestion || n.Kind == nodeproto.FrideUpdate && !outboundmsg.FrideStalled(n.Text)) && strings.TrimSpace(n.Question+n.Text) != "":
			ask, answered = &news[i], false
		}
	}
	return ask, answered
}

// answerFride takes the owner's answer to what FrIDE thread id asks. FrIDE
// works in its workspace on one machine: it cannot update or restart the
// core, build the app or reach another machine, and an answer that asked
// for one of these got only its refusals (FrIDE #475). So the answer goes
// to the brain that handed the work over, as the owner's message in their
// DM that quotes the question, just as a reply in WhatsApp does: the
// brain does what is its own to do and passes the rest on (fride_reply).
// A thread of another chat, whose brain does not have the owner's DM, gets
// it directly.
func (b *App) answerFride(ctx context.Context, id int64, answer string) error {
	t, err := b.store.GetFrideThread(ctx, id)
	if errors.Is(err, store.ErrNoFrideThread) {
		return apperr.New(apperr.NotFound, fmt.Sprintf("there is no FrIDE #%d", id))
	}
	if err != nil {
		return err
	}
	if t.State != store.FrideSent {
		return apperr.New(apperr.Conflict, fmt.Sprintf("FrIDE #%d waits for no answer (it is %s)", id, t.State))
	}
	owner, number, err := b.appOwner()
	if br := b.brainMgr.DMBrain(); err != nil || br == nil || br.ID() != t.Brain || t.Chat != owner {
		if _, err := b.fride.reply(ctx, id, answer); err != nil {
			return apperr.New(apperr.Conflict, err.Error())
		}
		return nil
	}
	news, err := b.store.FrideNews(ctx, id)
	if err != nil {
		return err
	}
	quote := outboundmsg.FrideNews{Thread: id, Node: b.fride.where(t.Node, t.Instance), Task: t.TaskID, Branch: t.Branch}
	if n, _ := frideAsked(news); n != nil {
		quote.Text, quote.Question, quote.Options, quote.Details = n.Text, n.Question, n.Options, n.Details
	}
	if err := b.store.AddFrideNews(ctx, store.FrideNewsItem{Thread: id, Kind: store.FrideAnswer, Text: answer}); err != nil {
		return err
	}
	m := brainruntime.Inbound{Inbound: chat.Inbound{JID: owner, Sender: number, Text: answer, Source: chat.SourceApp, At: time.Now(),
		Quoted: &chat.Quote{From: "fride", Text: outboundmsg.FrideQuestionQuote(quote)}}}
	go b.handleInbound(context.Background(), m)
	return nil
}

// appAnswer answers POST /api/app/questions/{id}: the answer goes back to
// the run that asked, as an answer in WhatsApp would; one to a FrIDE
// thread's question goes to the brain that handed FrIDE the work
// (answerFride).
func (b *App) appAnswer(ctx context.Context, id, answer string) error {
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return apperr.New(apperr.Invalid, "no answer")
	}
	if n, ok := strings.CutPrefix(id, frideAskPrefix); ok {
		thread, err := strconv.ParseInt(n, 10, 64)
		if err != nil {
			return apperr.New(apperr.NotFound, "no question "+id)
		}
		return b.answerFride(ctx, thread, answer)
	}
	a, err := b.store.ApprovalByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.New(apperr.NotFound, "no question "+id)
	}
	if err != nil {
		return err
	}
	if a.Kind == approvalKind {
		if answer != "approve" && answer != "deny" {
			return apperr.New(apperr.Invalid, "an approval takes approve or deny")
		}
		_, err := b.dashboardDecide(ctx, id, answer == "approve")
		return err
	}
	if got, ok := b.decide(ctx, id, store.ApprovalAnswered, answer, "app", answerAsMessage); !ok {
		return apperr.New(apperr.Conflict, "that question is "+got.Status+" already")
	}
	return nil
}
