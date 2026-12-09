package httpapi

import (
	"context"
	"io"
	"net/http"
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
	// Questions is GET /api/app/questions.
	Questions func(ctx context.Context) (AppQuestions, error)
	// Answer is POST /api/app/questions/{id}: an apperr.NotFound for no
	// such question, an apperr.Conflict for one already settled.
	Answer func(ctx context.Context, id, answer string) error
	// PushKey is GET /api/app/push, Subscribe POST /api/app/push: an
	// apperr.Invalid for a subscription to no known push service.
	PushKey   func(context.Context) (AppPush, error)
	Subscribe func(context.Context, webpush.Subscription) error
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
	Text   string `json:"text"`
	// Context is what else the run said about it.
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
