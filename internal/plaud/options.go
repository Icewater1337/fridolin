package plaud

import (
	"context"
	"io"
	"time"

	mediafiles "github.com/Icewater1337/fridolin/internal/media"
)

// Settings is the integration's live configuration, including its dashboard shape.
// The command projection's explicit conversion checks that every field is represented.
type Settings struct {
	Enabled         bool   `json:"enabled"`
	Brain           string `json:"brain,omitempty"`
	CLIPath         string `json:"cli_path,omitempty"`
	IntervalSeconds int    `json:"interval_seconds,omitempty"`
	Polished        bool   `json:"polished,omitempty"`
	Message         string `json:"message,omitempty"`
	BrainAccess     bool   `json:"brain_access,omitempty"`
	PhoneDir        string `json:"phone_dir,omitempty"`
	PhoneUpload     bool   `json:"phone_upload,omitempty"`
	Voice           bool   `json:"voice,omitempty"`
	VoiceBrain      string `json:"voice_brain,omitempty"`
	VoiceQuiet      bool   `json:"voice_quiet,omitempty"`
}

// Snapshot keeps one poll's policy and paths together.
type Snapshot struct {
	Plaud             Settings
	DataDir, MediaDir string
	QueueMaxPending   int
	OwnerChat         string
	Interval          time.Duration
	// Zone is the owner's time zone, the one a recording's date and time
	// are written in; nil is the process's.
	Zone *time.Location
}

// zone is cfg's Zone, else time.Local.
func (cfg *Snapshot) zone() *time.Location {
	if cfg == nil || cfg.Zone == nil {
		return time.Local
	}
	return cfg.Zone
}

// Options supplies startup paths and current settings without a config store.
type Options struct {
	PlaudDir, Home string
	// SiteDevices is where the site process reads the paired apps' keys
	// (<data_dir>/site/devices.json, config.Layout.SiteDevices).
	SiteDevices      string
	Settings         func() *Snapshot
	Target           func(id string) *Target
	HeldTarget       func() string
	Notify           func(context.Context, string, string) error
	FindCLI          func(string) (string, error)
	CLIVersion       func(string) string
	Environ          func(context.Context, string, string) []string
	DesktopContext   func(context.Context) context.Context
	Inbox            func(string) mediafiles.Inbox
	RunInterrupted   func(error) bool
	SiteURL          func() string
	AppSource        func() (string, error)
	AndroidToolchain func() (string, string, error)
	AppEnviron       func(context.Context, string, string) []string
	// AppBuilders lists the nodes that may build the app now (online,
	// android-build approved), the best first, for when this machine has
	// no toolchain; nil for none.
	AppBuilders func() []AppBuilder
	// BuildOnNode has node id build the app: source is plaud-android/ as
	// a gzip'd tar, props what the build is given; the APK goes to apk.
	// A failed build returns the end of Gradle's output with its error.
	BuildOnNode func(ctx context.Context, id string, source []byte, props map[string]string, apk io.Writer) (log string, err error)
	Runner      RunFunc
	// VoiceVote takes a spoken yes or no from the owner's paired phone,
	// asked in chat jid, as a vote on the approval waiting there. It
	// returns what the phone reads aloud and whether it took the words as
	// a vote (false: they go to the brain as any question). Nil for none.
	VoiceVote func(jid string, yes bool) (spoken string, took bool)
	// Transcribe is what the audio of a wake-word recording says (the
	// file's name gives its format), paid for by brain. Nil: such
	// recordings wait.
	Transcribe func(ctx context.Context, brain string, audio []byte, filename string) (string, error)
	// RealtimeToken mints a single-use token of a streaming
	// speech-to-text session and names its model, paid for by brain
	// (talk.go); Streamed counts the seconds a phone streamed with one.
	// Nil: the phone records a clip instead.
	RealtimeToken func(ctx context.Context, brain string) (token, model string, err error)
	Streamed      func(brain string, seconds float64)
}

// AppBuilder is a node that builds the phone app (android-build).
type AppBuilder struct {
	ID, Name string
}

// Target retains the selected runtime for a handoff. Its callbacks read
// that runtime's current reply settings and submit to that same runtime even
// when a reload replaces it with another brain bearing the same ID.
type Target struct {
	BrainID    string
	ReplyChat  func() string
	OtherOwner func(jid string) string
	Submit     func(jid, sender, text string, media []string, done func(error)) error
	// Ask hands the brain a voice question (voice mode), with media for a
	// recording from the pin: answer hears the text of its answer and
	// returns what jid gets of it, unless quiet, and done hears how the
	// run ended. partial, when set, hears the text of the answer's
	// current message while it is written. Nil where the brain takes no
	// questions.
	Ask func(jid, sender, text string, media []string, quiet bool, answer func(string) string, partial func(string), done func(error)) error
}

func (t *Target) ID() string { return t.BrainID }

// RunFunc executes one CLI call after login checks and serialization.
// out receives live output during browser sign-in; returned text is parsed by
// the poller. Nil uses the built-in process runner with Options.Environ.
type RunFunc func(ctx context.Context, bin, home string, out io.Writer, args ...string) (string, error)
