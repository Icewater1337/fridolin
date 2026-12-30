package httpapi

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/webpush"
	"github.com/Icewater1337/fridolin/internal/wiki"
)

// AppAPI serves the Fridolin app (docs/APP.md): the owner's DM with the
// brain that takes DMs, and the questions runs ask.
type AppAPI struct {
	// Chat is GET /api/app/chat: the last limit lines of the owner's DM.
	Chat func(ctx context.Context, limit int) (AppChat, error)
	// Say is POST /api/app/chat: the owner writes text in the DM.
	Say func(ctx context.Context, text string) error
	// Voice is POST /api/app/voice: a recording the owner sends in the DM,
	// as a voice note; contentType is the recording's media type.
	Voice func(ctx context.Context, contentType string, body io.Reader) error
	// Attach is one file of POST /api/app/attach: it saves body under the
	// media folder's incoming folder, as WhatsApp media is, and returns
	// the path. name is the sender's; the bridge sanitizes it.
	Attach func(ctx context.Context, name string, body io.Reader) (string, error)
	// SayFiles hands the saved files, with the caption, to the owner's DM:
	// all of them, or none when it fails (attach then deletes them).
	SayFiles func(ctx context.Context, text string, paths []string) error
	// Media is GET /api/app/media/{name}: a file the chat received, by its
	// name in the incoming folder. An apperr.NotFound for none.
	Media func(ctx context.Context, name string) (*os.File, error)
	// Questions is GET /api/app/questions.
	Questions func(ctx context.Context) (AppQuestions, error)
	// Answer is POST /api/app/questions/{id}: an apperr.NotFound for no
	// such question, an apperr.Conflict for one already settled.
	Answer func(ctx context.Context, id, answer string) error
	// PushKey is GET /api/app/push, Subscribe POST /api/app/push: an
	// apperr.Invalid for a subscription to no known push service.
	PushKey   func(context.Context) (AppPush, error)
	Subscribe func(context.Context, webpush.Subscription) error
	// Updates is GET /api/app/updates: the newest limit updates.
	Updates func(ctx context.Context, limit int) (AppUpdates, error)
	// ReadUpdates is POST /api/app/updates/read: every update up to id is read.
	ReadUpdates func(ctx context.Context, id int64) error
}

// AppUpdates is GET /api/app/updates: what runs and the bridge told the
// owner unasked, newest first, and how many of them are unread.
type AppUpdates struct {
	Items  []AppUpdate `json:"items"`
	Unread int         `json:"unread"`
}

// AppUpdate is one update.
type AppUpdate struct {
	ID int64 `json:"id"`
	// Kind is what sent it: agent, fride, node-agent, errand,
	// housekeeping, disk, brain or bridge.
	Kind string `json:"kind"`
	// Source names it: the agent, "FrIDE #12", the brain.
	Source string `json:"source"`
	Brain  string `json:"brain"`
	Text   string `json:"text"`
	// Link is the app's address of what it is about ("#runs"), "" for none.
	Link  string    `json:"link"`
	Alert bool      `json:"alert"`
	Read  bool      `json:"read"`
	At    time.Time `json:"at"`
}

// AppPush is GET /api/app/push: the key a browser subscribes with, and
// how many browsers did.
type AppPush struct {
	PublicKey string `json:"public_key"`
	Devices   int    `json:"devices"`
}

// AppChat is GET /api/app/chat.
type AppChat struct {
	// Brain is the brain that takes the owner's DMs, "" for none.
	Brain     string `json:"brain"`
	BrainName string `json:"brain_name"`
	// Working is true while a run for the DM goes or waits.
	Working bool `json:"working"`
	// Lines are the chat's history, oldest first.
	Lines []AppChatLine `json:"lines"`
	// Asks are the questions and approvals pending in the chat itself,
	// which the chat shows as buttons.
	Asks []AppQuestion `json:"asks"`
}

// AppChatLine is one line of the DM's history.
type AppChatLine struct {
	At string `json:"at"`
	// Who is owner, brain or other (a script, the bridge, someone else).
	Who  string `json:"who"`
	Text string `json:"text"`
	// Doc is the brain's Markdown as a tree, for the brain's lines.
	Doc []wiki.Node `json:"doc,omitempty"`
	// Files are the message's attachments.
	Files []AppFile `json:"files,omitempty"`
}

// AppFile is an attachment of a chat line: its name, and whether it is
// a voice message.
type AppFile struct {
	Name  string `json:"name"`
	Voice bool   `json:"voice,omitempty"`
	// Image is true for a picture the chat can show as a thumbnail,
	// from GET /api/app/media/{name}.
	Image bool `json:"image,omitempty"`
}

// AppQuestions is GET /api/app/questions: what runs ask the owner,
// newest first, those still open and the last settled ones.
type AppQuestions struct {
	Open     []AppQuestion `json:"open"`
	Answered []AppQuestion `json:"answered"`
}

// AppQuestion is one ask of a run.
type AppQuestion struct {
	// ID is the approval's id, or fride:<thread> for a FrIDE thread.
	ID string `json:"id"`
	// Kind is question, approval or fride.
	Kind string `json:"kind"`
	// Source says who asks: "scheduled agent morning-briefing", "FrIDE #12".
	Source string `json:"source"`
	Brain  string `json:"brain,omitempty"`
	// Text is the question, one or two short sentences
	// (outbound.AskMaxRunes at most).
	Text string `json:"text"`
	// Details is what else the run said about it, which a card keeps
	// collapsed; Context is the same, for readers from before details.
	Details string   `json:"details,omitempty"`
	Context string   `json:"context,omitempty"`
	Options []string `json:"options"`
	Risk    string   `json:"risk,omitempty"`
	// Status is pending, answered, approved, denied or expired.
	Status  string     `json:"status"`
	Answer  string     `json:"answer,omitempty"`
	Asked   time.Time  `json:"asked"`
	Expires *time.Time `json:"expires,omitempty"`
	Decided *time.Time `json:"decided,omitempty"`
}

// VoicePath takes the app's voice messages, whose body is the recording
// (CheckWrite).
const VoicePath = "/api/app/voice"

// maxVoiceBytes bounds a recording: about half an hour of Opus.
const maxVoiceBytes = 16 << 20

// AttachPath takes the app's attachments: multipart, a text field and up
// to maxAttachFiles file parts (CheckWrite). Each file is held to
// max_media_mb, the whole request to MaxUploadBody.
const AttachPath = "/api/app/attach"

const (
	maxAttachFiles = 10
	maxAttachText  = 64 << 10
)

// ImageTypes are the pictures the chat shows inline, by extension: never
// SVG, which can carry script.
var ImageTypes = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp"}

// attach answers POST /api/app/attach: nothing is handed to the brain
// unless every part was saved, and a refused request leaves none of its
// files in the incoming folder, which nothing else sweeps.
func (a *AppAPI) attach(w http.ResponseWriter, r *http.Request) {
	mr, err := r.MultipartReader()
	if err != nil {
		WriteErr(w, http.StatusBadRequest, "send multipart/form-data")
		return
	}
	var text string
	var paths []string
	handed := false
	defer func() {
		if !handed {
			for _, p := range paths {
				_ = os.Remove(p)
			}
		}
	}()
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			attachErr(w, err)
			return
		}
		switch p.FormName() {
		case "text":
			b, err := io.ReadAll(io.LimitReader(p, maxAttachText))
			if err != nil {
				attachErr(w, err)
				return
			}
			text = strings.TrimSpace(string(b))
		case "file":
			if len(paths) >= maxAttachFiles {
				WriteErr(w, http.StatusUnprocessableEntity, "too many files: at most 10 in one message")
				return
			}
			path, err := a.Attach(r.Context(), p.FileName(), p)
			if err != nil {
				attachErr(w, err)
				return
			}
			paths = append(paths, path)
		}
	}
	if text == "" && len(paths) == 0 {
		WriteErr(w, http.StatusUnprocessableEntity, "nothing to send")
		return
	}
	// SayFiles hands over all the files or, when it fails, none of them.
	if err := a.SayFiles(r.Context(), text, paths); err != nil {
		writeStatusErr(w, err)
		return
	}
	handed = true
	WriteJSON(w, http.StatusAccepted, OperationResponse{Status: "sent"})
}

func attachErr(w http.ResponseWriter, err error) {
	var mb *http.MaxBytesError
	if errors.As(err, &mb) {
		WriteErr(w, http.StatusRequestEntityTooLarge, "the upload is too large")
		return
	}
	writeStatusErr(w, err)
}

// media answers GET /api/app/media/{name}: a picture inline, anything
// else only as a download, and never sniffed into something else.
func (a *AppAPI) media(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	f, err := a.Media(r.Context(), name)
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	h := w.Header()
	if ct, ok := ImageTypes[strings.ToLower(filepath.Ext(name))]; ok {
		h.Set("Content-Type", ct)
	} else {
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
	h.Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, "", st.ModTime(), f)
}

// Register adds the routes.
func (a *AppAPI) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/app/chat", func(w http.ResponseWriter, r *http.Request) {
		limit := queryInt(r, "limit")
		if limit <= 0 || limit > 500 {
			limit = 100
		}
		out, err := a.Chat(r.Context(), limit)
		if err != nil {
			writeStatusErr(w, err)
			return
		}
		WriteJSONIfChanged(w, r, out)
	})
	mux.HandleFunc("POST /api/app/chat", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
		}
		if err := DecodeJSON(r, &req); err != nil {
			WriteErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := a.Say(r.Context(), req.Text); err != nil {
			writeStatusErr(w, err)
			return
		}
		WriteJSON(w, http.StatusAccepted, OperationResponse{Status: "sent"})
	})
	mux.HandleFunc("POST /api/app/voice", func(w http.ResponseWriter, r *http.Request) {
		if err := a.Voice(r.Context(), r.Header.Get("Content-Type"), r.Body); err != nil {
			writeStatusErr(w, err)
			return
		}
		WriteJSON(w, http.StatusAccepted, OperationResponse{Status: "sent"})
	})
	mux.HandleFunc("POST /api/app/attach", a.attach)
	mux.HandleFunc("GET /api/app/media/{name}", a.media)
	mux.HandleFunc("GET /api/app/questions", func(w http.ResponseWriter, r *http.Request) {
		out, err := a.Questions(r.Context())
		if err != nil {
			writeStatusErr(w, err)
			return
		}
		WriteJSONIfChanged(w, r, out)
	})
	mux.HandleFunc("GET /api/app/push", func(w http.ResponseWriter, r *http.Request) {
		out, err := a.PushKey(r.Context())
		if err != nil {
			writeStatusErr(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("POST /api/app/push", func(w http.ResponseWriter, r *http.Request) {
		var sub webpush.Subscription
		if err := DecodeJSON(r, &sub); err != nil {
			WriteErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := a.Subscribe(r.Context(), sub); err != nil {
			writeStatusErr(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, OperationResponse{Status: "subscribed"})
	})
	mux.HandleFunc("GET /api/app/updates", func(w http.ResponseWriter, r *http.Request) {
		limit := queryInt(r, "limit")
		if limit <= 0 || limit > 500 {
			limit = 100
		}
		out, err := a.Updates(r.Context(), limit)
		if err != nil {
			writeStatusErr(w, err)
			return
		}
		WriteJSONIfChanged(w, r, out)
	})
	mux.HandleFunc("POST /api/app/updates/read", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Upto int64 `json:"upto"`
		}
		if err := DecodeJSON(r, &req); err != nil {
			WriteErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := a.ReadUpdates(r.Context(), req.Upto); err != nil {
			writeStatusErr(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, OperationResponse{Status: "read"})
	})
	mux.HandleFunc("POST /api/app/questions/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Answer string `json:"answer"`
		}
		if err := DecodeJSON(r, &req); err != nil {
			WriteErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := a.Answer(r.Context(), r.PathValue("id"), req.Answer); err != nil {
			writeStatusErr(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, OperationResponse{Status: "answered"})
	})
}
