package manifest

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Icewater1337/fridolin/internal/jsonx"

	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/fsx"
	"github.com/Icewater1337/fridolin/internal/trigger"
)

// File is the file that turns a folder into a brain.
const File = "brain.json"

// DefaultPromptFile is the prompt file of a brain whose brain.json names
// none, and the one a new brain is scaffolded with.
const DefaultPromptFile = "brain-prompt.md"

// Manifest is a brain's portable description, stored as brain.json in
// the brain's own folder. Copy the folder to another machine (or restore it
// from a backup), add it in the dashboard, and the brain comes back with its
// routing and settings.
type Manifest struct {
	Version int    `json:"version"`
	ID      string `json:"id"`   // stable slug: history sender, sandbox profile and credential file names
	Name    string `json:"name"` // display name

	Routing Routing `json:"routing"`

	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	// Provider is the agent CLI this brain's runs start, in place of
	// config's agent_provider: "claude", "codex" or "antigravity"; ""
	// inherits it. Model and Effort are Claude's, used by "claude" only.
	Provider Provider `json:"provider,omitempty"`
	// DisallowedTools overrides the global list; nil inherits it, [] allows all.
	DisallowedTools *[]string `json:"disallowed_tools,omitempty"`

	// PromptFile is the prompt file sent ahead of each message, relative to
	// the folder (default DefaultPromptFile). It must stay inside the folder.
	PromptFile string `json:"prompt_file,omitempty"`

	// ReplyChat is where replies go for messages that did not come from a
	// chat — files handed in through /ingest. Default: derived from routing.
	ReplyChat string `json:"reply_chat,omitempty"`

	// Observe is what the brain does with untagged group messages:
	// ObserveHistory (the default) or ObserveRun, see observe.go.
	Observe string `json:"observe,omitempty"`

	// Approvals is whether request_approval asks the owner (ApprovalsAsk,
	// the default) or answers approved at once (ApprovalsAuto).
	Approvals string `json:"approvals,omitempty"`

	// LiveSession is whether the brain keeps one Claude Code session
	// running and wakes it with each message (LiveSessionOwnerDM) instead
	// of starting `claude -p` per message (LiveSessionOff, the default).
	LiveSession string `json:"live_session,omitempty"`

	// Presence false keeps the bridge from showing "typing…" in the
	// brain's chats while it works, and from marking the messages it
	// takes as read there; nil or true leaves it to whatsapp.presence.
	Presence *bool `json:"presence,omitempty"`

	// Notifications is where what the brain's runs tell the owner unasked
	// goes (docs/APP.md, "Updates"): NotificationsApp, the default, to the
	// app's Updates tab; NotificationsWhatsApp to the owner's WhatsApp
	// chat, as before. Replies to what the owner wrote stay in the chat.
	Notifications string `json:"notifications,omitempty"`

	Backup Backup `json:"backup"`

	// Calendar is the Google account this brain signed in with and the
	// calendars it may use. Set by "Connect Google Calendar" in the dashboard.
	Calendar *Calendar `json:"calendar,omitempty"`

	// Role is RoleCore for the one brain that may reach the others
	// through its grants, "" for every other brain (a sub-brain).
	Role string `json:"role,omitempty"`
	// Grants are, on the core brain only, what it may do with each other
	// brain, by that brain's id: GrantDelegate, GrantRead, GrantFiles.
	Grants map[string][]string `json:"grants,omitempty"`
	// Memory is how the brain's memory index serves its runs; nil leaves
	// it as it was before there was one: nothing recalled, no
	// consolidation.
	Memory *Memory `json:"memory,omitempty"`
	// Schedules are the brain's scheduled agents (schedule.go).
	Schedules []Schedule `json:"schedules,omitempty"`
	// Files is how the Files page and the site take uploads into the
	// brain's folder (docs/FILES.md, "Uploads"); nil takes them only from
	// you.
	Files *Files `json:"files,omitempty"`
	// GitHub is the GitHub access of the runs that answer the owner: their
	// direct messages and the Plaud Sync app's voice questions, never a
	// group, a hand-off or another brain's task. Each such run gets a token
	// for these repositories and permissions as gh's login, minted as it
	// starts and ended with it (chat.GitHubGrant), as a scheduled agent's
	// github does for its runs. nil gives them none.
	GitHub *chat.GitHubGrant `json:"github,omitempty"`
	// Errands lets the core brain have Fridolin write to people who are
	// not in allowed_numbers and carry the conversation with them
	// (docs/BRAINS.md, "Errands"); nil, the default, does not.
	Errands *Errands `json:"errands,omitempty"`
	// NodePolicy limits, per folder and everything inside it, where its
	// copies may land and which nodes may run which work on it
	// (nodepolicy.go); nil limits nothing.
	NodePolicy []NodeRule `json:"node_policy,omitempty"`
}

// Errands is brain.json's "errands": how Fridolin introduces itself when
// it writes to someone for the core brain.
type Errands struct {
	// OwnerName is how Fridolin names the owner to the people it writes
	// to, and to its errands' runs.
	OwnerName string `json:"owner_name"`
	// Intro opens Fridolin's first message to someone, as the bridge
	// sends it; "" is "Hi, this is Fridolin, <owner_name>'s assistant."
	Intro string `json:"intro,omitempty"`
	// Model is the OpenAI model of the errands' runs in Codex mode; ""
	// is gpt-5. In Claude mode they run on the brain's model.
	Model string `json:"model,omitempty"`
	// Persona is how Fridolin comes across to the people it talks with;
	// "" is errand.DefaultStyle.
	Persona string `json:"persona,omitempty"`
	// Profile is what Fridolin may tell anyone it talks with about the
	// owner. Each person's standing brief and each errand's brief add to
	// it.
	Profile string `json:"profile,omitempty"`
	// Calendar is how far the errands may use the brain's calendar; nil
	// is not at all.
	Calendar *ErrandCalendar `json:"calendar,omitempty"`
}

// ErrandCalendar is brain.json's errands.calendar (docs/BRAINS.md,
// "Calendar in errands"): the errands may offer the free times of the
// brain's calendar and, with Mode book_after_yes or book, book one,
// within these hours. Each person and each errand may narrow it.
type ErrandCalendar struct {
	// Mode is off, offer, book_after_yes or book (ErrandCalendarModes);
	// "" is off.
	Mode string `json:"mode"`
	// Days are the weekdays, "mon" to "sun"; none is Monday to Friday.
	Days []string `json:"days,omitempty"`
	// From and To are the hours of those days, "HH:MM"; "" is 08:00 and
	// 20:00.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	// DaysAhead is how many days ahead; 0 is 14.
	DaysAhead int `json:"days_ahead,omitempty"`
	// MaxMinutes is the longest booking; 0 is 90.
	MaxMinutes int `json:"max_minutes,omitempty"`
	// InPersonBlocked is when a conversation the other person began may
	// never be offered an in-person meeting; nil is Monday to Friday,
	// 08:00 to 17:00. Remote meetings always go to the owner first.
	InPersonBlocked *ErrandBlocked `json:"in_person_blocked,omitempty"`
}

// ErrandBlocked is errands.calendar.in_person_blocked: the hours of the
// owner's working days that are never free for an in-person meeting,
// whatever the calendar says (docs/BRAINS.md, "Asked about your time").
type ErrandBlocked struct {
	// Days are the weekdays, "mon" to "sun"; none is Monday to Friday.
	Days []string `json:"days,omitempty"`
	// From and To are "HH:MM"; "" is 08:00 and 17:00.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// Blocked returns the blocked weekdays and hours (minutes after
// midnight) of c, the defaults when it sets none.
func (c ErrandCalendar) Blocked() (days []time.Weekday, from, to int) {
	b := ErrandBlocked{}
	if c.InPersonBlocked != nil {
		b = *c.InPersonBlocked
	}
	days = ErrandCalendar{Days: b.Days}.Weekdays()
	from, to = 8*60, 17*60
	if m, ok := clockMinutes(b.From); ok {
		from = m
	}
	if m, ok := clockMinutes(b.To); ok {
		to = m
	}
	return days, from, to
}

// The defaults and limits of errands.calendar.
const (
	ErrandCalendarDaysAhead    = 14
	MaxErrandCalendarDaysAhead = 60
	ErrandCalendarMaxMinutes   = 90
	MaxErrandCalendarMinutes   = 480
)

// ErrandCalendarModes are errands.calendar's modes, least first; the
// errand package names each.
func ErrandCalendarModes() []string { return []string{"off", "offer", "book_after_yes", "book"} }

// errandWeekdays are errands.calendar's days.
var errandWeekdays = map[string]time.Weekday{"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday, "thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday}

// Level is c's Mode, "" read as off.
func (c ErrandCalendar) Level() string {
	if c.Mode == "" {
		return "off"
	}
	return c.Mode
}

// Weekdays are c's days, Monday to Friday when it names none.
func (c ErrandCalendar) Weekdays() []time.Weekday {
	if len(c.Days) == 0 {
		return []time.Weekday{time.Monday, time.Tuesday, time.Wednesday, time.Thursday, time.Friday}
	}
	var out []time.Weekday
	for _, d := range c.Days {
		if w, ok := errandWeekdays[d]; ok && !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	return out
}

// Hours are c's hours as minutes after midnight.
func (c ErrandCalendar) Hours() (from, to int) {
	from, to = 8*60, 20*60
	if m, ok := clockMinutes(c.From); ok {
		from = m
	}
	if m, ok := clockMinutes(c.To); ok {
		to = m
	}
	return from, to
}

// Ahead is c's DaysAhead, or its default.
func (c ErrandCalendar) Ahead() int {
	if c.DaysAhead == 0 {
		return ErrandCalendarDaysAhead
	}
	return c.DaysAhead
}

// Longest is c's MaxMinutes, or its default.
func (c ErrandCalendar) Longest() int {
	if c.MaxMinutes == 0 {
		return ErrandCalendarMaxMinutes
	}
	return c.MaxMinutes
}

// clockMinutes reads "HH:MM", 00:00 to 24:00.
func clockMinutes(s string) (int, bool) {
	var h, m int
	if len(s) != 5 || s[2] != ':' {
		return 0, false
	}
	if _, err := fmt.Sscanf(s, "%02d:%02d", &h, &m); err != nil || h > 24 || m > 59 || (h == 24 && m > 0) {
		return 0, false
	}
	return h*60 + m, true
}

func validateErrandCalendar(c ErrandCalendar) error {
	switch {
	case !slices.Contains(ErrandCalendarModes(), c.Level()):
		return fmt.Errorf("errands.calendar.mode is one of %s", strings.Join(ErrandCalendarModes(), ", "))
	case c.DaysAhead < 0 || c.DaysAhead > MaxErrandCalendarDaysAhead:
		return fmt.Errorf("errands.calendar.days_ahead is 1 to %d", MaxErrandCalendarDaysAhead)
	case c.MaxMinutes < 0 || c.MaxMinutes > MaxErrandCalendarMinutes:
		return fmt.Errorf("errands.calendar.max_minutes is 15 to %d", MaxErrandCalendarMinutes)
	case c.MaxMinutes != 0 && c.MaxMinutes < 15:
		return fmt.Errorf("errands.calendar.max_minutes is 15 to %d", MaxErrandCalendarMinutes)
	}
	for _, d := range c.Days {
		if _, ok := errandWeekdays[d]; !ok {
			return fmt.Errorf("errands.calendar.days are mon, tue, wed, thu, fri, sat and sun, not %q", d)
		}
	}
	for name, v := range map[string]string{"from": c.From, "to": c.To} {
		if _, ok := clockMinutes(v); v != "" && !ok {
			return fmt.Errorf("errands.calendar.%s is a time as HH:MM, not %q", name, v)
		}
	}
	if from, to := c.Hours(); to <= from {
		return errors.New("errands.calendar.to must come after its from")
	}
	if b := c.InPersonBlocked; b != nil {
		if err := validateErrandCalendar(ErrandCalendar{Days: b.Days, From: b.From, To: b.To}); err != nil {
			return errors.New(strings.Replace(err.Error(), "errands.calendar.", "errands.calendar.in_person_blocked.", 1))
		}
		if _, from, to := c.Blocked(); to <= from {
			return errors.New("errands.calendar.in_person_blocked.to must come after its from")
		}
	}
	return nil
}

// The limits of brain.json's errands.
const (
	MaxErrandOwnerName = 60
	MaxErrandIntro     = 300
	MaxErrandPersona   = 500
	MaxErrandProfile   = 2000
)

var errandModelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,79}$`)

// ValidateErrands checks brain.json's errands.
func ValidateErrands(e Errands) error {
	name := strings.TrimSpace(e.OwnerName)
	switch {
	case name == "":
		return errors.New("errands.owner_name is how Fridolin names you to the people it writes to: set it")
	case len([]rune(name)) > MaxErrandOwnerName || strings.ContainsAny(name, "\r\n"):
		return fmt.Errorf("errands.owner_name must be one line of at most %d characters", MaxErrandOwnerName)
	case len([]rune(e.Intro)) > MaxErrandIntro:
		return fmt.Errorf("errands.intro must be at most %d characters", MaxErrandIntro)
	case len([]rune(e.Persona)) > MaxErrandPersona:
		return fmt.Errorf("errands.persona must be at most %d characters", MaxErrandPersona)
	case len([]rune(e.Profile)) > MaxErrandProfile:
		return fmt.Errorf("errands.profile must be at most %d characters", MaxErrandProfile)
	case e.Model != "" && !errandModelRe.MatchString(e.Model):
		return fmt.Errorf("errands.model %q is not a model name", e.Model)
	}
	if e.Calendar != nil {
		return validateErrandCalendar(*e.Calendar)
	}
	return nil
}

// Files is brain.json's "files": the folders that take uploads from site
// roles allowed to upload to the brain, and what becomes of an upload.
type Files struct {
	Uploads []UploadFolder `json:"uploads,omitempty"`
}

// UploadFolder is a folder that takes uploads, with its subfolders.
type UploadFolder struct {
	// Folder is relative to the brain folder, with / between names:
	// "documents", "inbox/scans".
	Folder string `json:"folder"`
	// ToBrain hands an upload to the brain, as a file sent on WhatsApp,
	// which files it where it belongs; off, the file lands in the folder.
	ToBrain bool `json:"to_brain,omitempty"`
}

// ValidUploadFolder reports whether folder may be an upload folder: a
// relative path of plain names, none of them hidden.
func ValidUploadFolder(folder string) bool {
	if folder == "" || len(folder) > 200 || strings.ContainsAny(folder, "\\\x00\r\n") || !utf8.ValidString(folder) {
		return false
	}
	for seg := range strings.SplitSeq(folder, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
			return false
		}
	}
	return true
}

// UploadRule is the upload folder rel (a cleaned path in the brain
// folder) lies in, the deepest one, and whether there is one.
func (f *Files) UploadRule(rel string) (UploadFolder, bool) {
	var best UploadFolder
	found := false
	if f == nil {
		return best, false
	}
	for _, u := range f.Uploads {
		if (rel == u.Folder || strings.HasPrefix(rel, u.Folder+"/")) && (!found || len(u.Folder) > len(best.Folder)) {
			best, found = u, true
		}
	}
	return best, found
}

// RoleCore marks the core brain (Manifest.Role).
const RoleCore = "core"

// What the core brain may do with a sub-brain (Manifest.Grants).
const (
	// GrantDelegate lets the core hand the sub-brain a bounded task and
	// receive its result.
	GrantDelegate = "delegate"
	// GrantRead lets the core read the sub-brain's memories/**/*.md and
	// skills/**.
	GrantRead = "read"
	// GrantFiles lets the core fetch files from the sub-brain's vault
	// paths, once there is a vault.
	GrantFiles = "files"
)

// validRoles and validGrants are the values brain.json may give role and
// a grant (TestSchemaEnumsAreTheBridgesValues).
var (
	validRoles  = map[string]bool{"": true, RoleCore: true}
	validGrants = map[string]bool{GrantDelegate: true, GrantRead: true, GrantFiles: true}
)

// ValidRole reports whether role is a role brain.json may name.
func ValidRole(role string) bool { return validRoles[role] }

// Roles returns the accepted roles, the unset one included.
func Roles() []string { return slices.Sorted(maps.Keys(validRoles)) }

// GrantKinds returns what a grant may hold, in order.
func GrantKinds() []string { return slices.Sorted(maps.Keys(validGrants)) }

// IsCore reports whether the manifest is the core brain's.
func (m Manifest) IsCore() bool { return m.Role == RoleCore }

// Granted reports whether the manifest grants kind on brain id. Only a
// core brain's grants count; Validate refuses them elsewhere.
func (m Manifest) Granted(id, kind string) bool {
	return m.IsCore() && slices.Contains(m.Grants[id], kind)
}

// GrantedTo lists, sorted, the brains the manifest grants kind on, or
// every brain it grants anything on for kind "".
func (m Manifest) GrantedTo(kind string) []string {
	var out []string
	for id, kinds := range m.Grants {
		if m.IsCore() && (kind == "" && len(kinds) > 0 || m.Granted(id, kind)) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// validateGrants checks role and grants on their own: grants only on the
// core brain, never on itself, of known kinds and each kind once. Whether
// the brains they name exist is the registry's to check, against the
// other brains.
func (m *Manifest) validateGrants() error {
	if !ValidRole(m.Role) {
		return fmt.Errorf("brain %q: role %q must be %q or left out", m.ID, m.Role, RoleCore)
	}
	if len(m.Grants) > 0 && !m.IsCore() {
		return fmt.Errorf("brain %q: only the core brain (role %q) may have grants; a sub-brain cannot reach other brains", m.ID, RoleCore)
	}
	for _, id := range slices.Sorted(maps.Keys(m.Grants)) {
		if !ValidID(id) {
			return fmt.Errorf("brain %q: grant for %q, which is not a brain id", m.ID, id)
		}
		if id == m.ID {
			return fmt.Errorf("brain %q: the core brain cannot grant itself anything", m.ID)
		}
		seen := map[string]bool{}
		for _, kind := range m.Grants[id] {
			if !validGrants[kind] {
				return fmt.Errorf("brain %q: grant %q for %q must be one of %s", m.ID, kind, id, strings.Join(GrantKinds(), ", "))
			}
			if seen[kind] {
				return fmt.Errorf("brain %q: grant %q for %q is listed twice", m.ID, kind, id)
			}
			seen[kind] = true
		}
	}
	return nil
}

// Memory is a brain's memory index settings (docs/BRAINS.md, Memory).
type Memory struct {
	// Inject puts the owner's messages and the brain's own notes that
	// match a new message into its run's prompt, with their sources.
	// Never what anyone else wrote.
	Inject bool `json:"inject,omitempty"`
	// TopK is the most chunks one prompt gets (default 5, at most 20).
	TopK int `json:"top_k,omitempty"`
	// MaxChars is the most characters of them in all (default 2000, at
	// most 20000).
	MaxChars int `json:"max_chars,omitempty"`
	// Consolidate is when the brain runs skills/memory-consolidation.md,
	// "weekly sun 18:00" or "daily 07:00" in the bridge's time zone; ""
	// never.
	Consolidate string `json:"consolidate,omitempty"`
}

// Bounds of Memory's numbers.
const (
	MaxMemoryTopK     = 20
	MaxMemoryMaxChars = 20000
)

// MemoryOf is m's memory settings, the zero value for none.
func MemoryOf(m Manifest) Memory {
	if m.Memory == nil {
		return Memory{}
	}
	return *m.Memory
}

// Calendar is a brain's Google Calendar access. Google grants access to
// a whole account; the calendar tool keeps the brain to the calendars listed
// here.
type Calendar struct {
	Account   string   `json:"account"`
	Calendars []string `json:"calendars"`
	Default   string   `json:"default"`
}

// Routing decides which chats a brain answers.
type Routing struct {
	HandlesDMs bool     `json:"handles_dms"`
	Default    bool     `json:"default"`
	Groups     []string `json:"groups"`
	// AnswerFiles and AnswerForwards say whether, in the brain's groups, a
	// file (a photo, document, voice note or video) and a forwarded
	// message address the bridge, which then answers them. Unset is true,
	// as it always was. False makes them chatter the brain reads without
	// answering; a file is then not even downloaded, and only its caption
	// is read.
	AnswerFiles    *bool `json:"answer_files,omitempty"`
	AnswerForwards *bool `json:"answer_forwards,omitempty"`
}

// Backup controls where this brain's folder is backed up: the cloud (the
// Google Drive backup, the vault's snapshots and its cold tier) and the
// node targets of vault.targets (docs/BRAINS.md, "Backups").
type Backup struct {
	// Enabled off leaves the folder out of every backup.
	Enabled bool `json:"enabled"`
	// Exclude lists rclone filter globs, relative to the brain folder:
	// "node_modules/", "*.log", "/big-folder/". What they name stays out
	// of the cloud and out of the node targets.
	Exclude []string `json:"exclude"`
	// Targets says which targets get the folder, by "cloud" and
	// "node:<target>". Unset, the cloud gets it and no node target does:
	// what a brain.json without it always meant.
	Targets map[string]bool `json:"targets,omitempty"`
	// NodeOnly lists paths, in Exclude's syntax, that never go to the
	// cloud but do go to the node targets the brain chooses: "/work/".
	// One also listed in Exclude goes to the node targets all the same.
	NodeOnly []string `json:"node_only,omitempty"`
}

// TargetCloud is the cloud's key in Backup.Targets; a node target's is
// TargetNodePrefix and its name.
const (
	TargetCloud      = "cloud"
	TargetNodePrefix = "node:"
)

var targetNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// ValidTargetKey reports whether key may be a key of Backup.Targets.
func ValidTargetKey(key string) bool {
	name, ok := strings.CutPrefix(key, TargetNodePrefix)
	return key == TargetCloud || ok && targetNameRe.MatchString(name)
}

// Cloud reports whether the cloud gets the folder at all.
func (b Backup) Cloud() bool {
	on, set := b.Targets[TargetCloud]
	return b.Enabled && (!set || on)
}

// Node reports whether the node target named name gets the folder.
func (b Backup) Node(name string) bool {
	return b.Enabled && b.Targets[TargetNodePrefix+name]
}

// CloudExcludes are what stays out of the cloud: Exclude and NodeOnly.
func (b Backup) CloudExcludes() []string {
	return append(slices.Clone(b.Exclude), b.NodeOnly...)
}

// NodeExcludes are what stays out of a node target: Exclude, less what
// NodeOnly lists too.
func (b Backup) NodeExcludes() []string {
	return slices.DeleteFunc(slices.Clone(b.Exclude), func(x string) bool { return slices.Contains(b.NodeOnly, x) })
}

// DefaultBackupExcludes returns a fresh list for each new brain: rebuildable
// or ephemeral files that only cost upload time.
func DefaultBackupExcludes() []string {
	return []string{"node_modules/", "*.log", ".DS_Store", ".venv/", "__pycache__/"}
}

// Version is the version of brain.json this bridge reads and
// writes. A newer one is refused, see checkManifestVersion.
const Version = 1

// ErrTooNew means a brain.json is of a version newer than this
// bridge reads.
var ErrTooNew = errors.New("a newer Fridolin wrote it, and this one would drop the settings it does not know")

// checkManifestVersion refuses a brain.json of version v when that is newer
// than this bridge's: it may have fields this one does not know, which
// writing it back would drop, or ones that mean something else now.
func checkManifestVersion(v int) error {
	if v > Version {
		return fmt.Errorf("version %d is newer than the version %d this build of Fridolin reads: %w", v, Version, ErrTooNew)
	}
	return nil
}

var brainIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)

// Validate checks the manifest on its own (not against other brains).
func (m *Manifest) Validate() error {
	if !ValidID(m.ID) {
		return fmt.Errorf("brain id %q must be 1–40 lowercase letters, digits, - or _", m.ID)
	}
	if strings.TrimSpace(m.Name) == "" {
		return fmt.Errorf("brain %q needs a name", m.ID)
	}
	if !ValidEffort(m.Effort) {
		return fmt.Errorf("brain %q: effort %q must be one of low, medium, high, xhigh, max", m.ID, m.Effort)
	}
	if !ValidProvider(m.Provider) {
		return fmt.Errorf("brain %q: provider %q must be claude, codex or antigravity", m.ID, m.Provider)
	}
	if !ValidObserve(m.Observe) {
		return fmt.Errorf("brain %q: observe %q must be %q or %q", m.ID, m.Observe, ObserveHistory, ObserveRun)
	}
	if !ValidApprovals(m.Approvals) {
		return fmt.Errorf("brain %q: approvals %q must be %q or %q", m.ID, m.Approvals, ApprovalsAsk, ApprovalsAuto)
	}
	if !ValidNotifications(m.Notifications) {
		return fmt.Errorf("brain %q: notifications %q must be %q or %q", m.ID, m.Notifications, NotificationsApp, NotificationsWhatsApp)
	}
	if !ValidLiveSession(m.LiveSession) {
		return fmt.Errorf("brain %q: live_session %q must be %q or %q", m.ID, m.LiveSession, LiveSessionOff, LiveSessionOwnerDM)
	}
	if m.PromptFile != "" {
		if filepath.IsAbs(m.PromptFile) || strings.HasPrefix(filepath.Clean(m.PromptFile), "..") {
			return fmt.Errorf("brain %q: prompt_file must be a path inside the brain folder", m.ID)
		}
	}
	for _, g := range m.Routing.Groups {
		if !chat.IsGroupJID(g) {
			return fmt.Errorf("brain %q: %q is not a group JID (…@g.us)", m.ID, g)
		}
	}
	if c := m.Calendar; c != nil {
		for _, id := range append(append([]string{}, c.Calendars...), c.Account, c.Default) {
			if strings.ContainsAny(id, "\r\n,") {
				return fmt.Errorf("brain %q: calendar id %q is not valid", m.ID, id)
			}
		}
	}
	if mem := m.Memory; mem != nil {
		if mem.TopK < 0 || mem.TopK > MaxMemoryTopK {
			return fmt.Errorf("brain %q: memory.top_k must be between 1 and %d, or 0 for the default, not %d", m.ID, MaxMemoryTopK, mem.TopK)
		}
		if mem.MaxChars < 0 || mem.MaxChars > MaxMemoryMaxChars {
			return fmt.Errorf("brain %q: memory.max_chars must be between 1 and %d, or 0 for the default, not %d", m.ID, MaxMemoryMaxChars, mem.MaxChars)
		}
		if mem.Consolidate != "" {
			sc, err := trigger.ParseSchedule(mem.Consolidate, time.UTC)
			if err == nil && sc.Kind == trigger.ScheduleOnce {
				err = errors.New("it must repeat")
			}
			if err != nil {
				return fmt.Errorf("brain %q: memory.consolidate %q must be \"weekly DAY HH:MM\" or \"daily HH:MM\": %v", m.ID, mem.Consolidate, err)
			}
		}
	}
	for _, x := range m.Backup.Exclude {
		if strings.ContainsAny(x, "\r\n") || strings.HasPrefix(strings.TrimSpace(x), "+") {
			return fmt.Errorf("brain %q: backup exclude %q is not a valid pattern", m.ID, x)
		}
	}
	for _, x := range m.Backup.NodeOnly {
		if strings.TrimSpace(x) == "" || strings.ContainsAny(x, "\r\n") || strings.HasPrefix(strings.TrimSpace(x), "+") {
			return fmt.Errorf("brain %q: backup node_only %q is not a valid pattern", m.ID, x)
		}
	}
	for key := range m.Backup.Targets {
		if !ValidTargetKey(key) {
			return fmt.Errorf("brain %q: backup target %q must be %q or \"node:<target>\", a target of vault.targets", m.ID, key, TargetCloud)
		}
	}
	if f := m.Files; f != nil {
		seen := map[string]bool{}
		for _, u := range f.Uploads {
			if !ValidUploadFolder(u.Folder) {
				return fmt.Errorf("brain %q: files.uploads folder %q must be a path inside the brain folder, of names that do not start with a dot", m.ID, u.Folder)
			}
			if seen[u.Folder] {
				return fmt.Errorf("brain %q: files.uploads lists %q twice", m.ID, u.Folder)
			}
			seen[u.Folder] = true
		}
	}
	if m.Errands != nil {
		if err := ValidateErrands(*m.Errands); err != nil {
			return fmt.Errorf("brain %q: %w", m.ID, err)
		}
	}
	if m.GitHub != nil {
		if err := ValidateGitHubGrant(*m.GitHub); err != nil {
			return fmt.Errorf("brain %q: %w", m.ID, err)
		}
	}
	if err := validateNodePolicy(m.NodePolicy); err != nil {
		return fmt.Errorf("brain %q: %w", m.ID, err)
	}
	if err := m.validateSchedules(); err != nil {
		return err
	}
	return m.validateGrants()
}

// Normalized returns a copy with defaults filled in, so two manifests that
// mean the same thing compare equal.
func (m Manifest) Normalized() Manifest {
	if m.Version == 0 {
		m.Version = Version
	}
	if m.PromptFile == "" {
		m.PromptFile = DefaultPromptFile
	}
	if m.Observe == "" {
		m.Observe = ObserveHistory
	}
	if m.Approvals == "" {
		m.Approvals = ApprovalsAsk
	}
	if m.Routing.Groups == nil {
		m.Routing.Groups = []string{}
	}
	if m.Backup.Exclude == nil {
		m.Backup.Exclude = []string{}
	}
	if len(m.Backup.Targets) == 0 {
		m.Backup.Targets = nil
	} else {
		m.Backup.Targets = maps.Clone(m.Backup.Targets)
	}
	if len(m.Backup.NodeOnly) == 0 {
		m.Backup.NodeOnly = nil
	}
	// Sorted, so that the same grants in another order compare equal; a
	// brain granted nothing is left out. A copy: m shares the map.
	var grants map[string][]string
	for id, kinds := range m.Grants {
		if len(kinds) > 0 {
			if grants == nil {
				grants = map[string][]string{}
			}
			grants[id] = slices.Sorted(slices.Values(kinds))
		}
	}
	m.Grants = grants
	if len(m.Schedules) == 0 {
		m.Schedules = nil
	}
	if len(m.NodePolicy) == 0 {
		m.NodePolicy = nil
	} else {
		m.NodePolicy = slices.Clone(m.NodePolicy)
		slices.SortFunc(m.NodePolicy, func(a, b NodeRule) int { return strings.Compare(a.Folder, b.Folder) })
	}
	if m.Files != nil {
		if len(m.Files.Uploads) == 0 {
			m.Files = nil
		} else {
			m.Files = &Files{Uploads: slices.Clone(m.Files.Uploads)}
			slices.SortFunc(m.Files.Uploads, func(a, b UploadFolder) int { return strings.Compare(a.Folder, b.Folder) })
		}
	}
	return m
}

// Equal reports whether two manifests describe the same brain.
func (m Manifest) Equal(o Manifest) bool {
	a, _ := json.Marshal(m.Normalized())
	b, _ := json.Marshal(o.Normalized())
	return string(a) == string(b)
}

// Read loads <dir>/brain.json. It returns os.ErrNotExist (wrapped)
// when the folder is not a brain yet. The brain may write the file, and
// the bridge reads it outside the sandbox (for the drift check, too), so
// it goes as fsx.ReadBrainFile reads: nothing outside the folder, no symlink,
// only a regular file, so that a FIFO cannot hang a reload.
func Read(dir string) (*Manifest, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, File), err)
	}
	defer root.Close()
	return ReadRoot(root)
}

// ReadRoot keeps inspection and transaction reads on their pinned folder.
func ReadRoot(root *os.Root) (*Manifest, error) {
	path := filepath.Join(root.Name(), File)
	data, err := fsx.ReadBrainFileRoot(root, File)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	m, err := Decode(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	warnUnknownManifestKeys(path, data)
	return m, nil
}

// ReadBackup reads from the brain.json in dir only what says which of the
// folder's files may leave this machine: its version, its id, "backup" and
// "node_policy"; the rest of the manifest it returns is empty. A mistake in
// any other setting, such as text where an object belongs, does not get in
// the way, so that it cannot take the whole folder out of the backups. A
// file that is not JSON, one of a newer version, or a mistake in those
// settings themselves is an error as for Read.
func ReadBackup(dir string) (*Manifest, error) {
	path := filepath.Join(dir, File)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	defer root.Close()
	data, err := fsx.ReadBrainFileRoot(root, File)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var p struct {
		Version    int        `json:"version"`
		ID         string     `json:"id"`
		Backup     Backup     `json:"backup"`
		NodePolicy []NodeRule `json:"node_policy"`
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("%s: %w", path, JSONError(err))
	}
	if err := checkManifestVersion(p.Version); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &Manifest{Version: p.Version, ID: p.ID, Backup: p.Backup, NodePolicy: p.NodePolicy}, nil
}

// Decode decodes the contents of a brain.json, with defaults filled
// in. It does not validate them, but refuses a newer version's.
func Decode(data []byte) (*Manifest, error) {
	m := &Manifest{}
	if err := json.Unmarshal(data, m); err != nil {
		return nil, JSONError(err)
	}
	if err := checkManifestVersion(m.Version); err != nil {
		return nil, err
	}
	n := m.Normalized()
	return &n, nil
}

// loggedManifestKeys holds, for each brain.json, the unknown keys last
// logged for it: the dashboard reads every brain.json each time it asks
// for the brains, and must not log the same ones each time.
var loggedManifestKeys sync.Map // path → the keys, joined

// warnUnknownManifestKeys logs the keys data, the brain.json at path, has
// but no field takes, by their path, such as routing.handles_dm. They are
// left out where the bridge uses the manifest, and dropped from the file
// the next time the dashboard writes it.
func warnUnknownManifestKeys(path string, data []byte) {
	keys := slices.DeleteFunc(jsonx.UnknownKeys(data, reflect.TypeFor[Manifest](), ""), retiredManifestKey)
	joined := strings.Join(keys, " ")
	if prev, ok := loggedManifestKeys.Swap(path, joined); ok && prev == joined || !ok && joined == "" {
		return
	}
	if len(keys) > 0 {
		log.Printf("brain %s: ignoring unknown fields %v (an edit in the dashboard drops them)", path, keys)
	}
}

// retiredManifestKey reports whether k is a brain.json key that an
// older fridolin read and this one ignores without a word. compat:
// "sandbox" chose the Docker Sandbox runtime for brains, removed in
// 2026-10 (docs/VISION.md, "Why not Docker Sandboxes for brains"); a
// brain.json that still has it loads as before, and the next edit in
// the dashboard drops it.
func retiredManifestKey(k string) bool {
	return k == "sandbox" || strings.HasPrefix(k, "sandbox.")
}

// Encode returns the contents Write writes for m, or why m
// is not a valid manifest.
func Encode(m *Manifest) ([]byte, error) {
	n := m.Normalized()
	if err := n.Validate(); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(n, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// ErrExists means a brain.json is already there and overwrite was off.
var ErrExists = errors.New("brain.json already exists")

// Write writes <dir>/brain.json. Without overwrite it refuses to
// replace an existing file.
func Write(dir string, m *Manifest, overwrite bool) error {
	data, err := Encode(m)
	if err != nil {
		return err
	}
	return writeManifestData(dir, data, overwrite)
}

// writeManifestData writes data, a brain.json Encode made, as
// Write does. It refuses to replace a brain.json of a newer
// version, whose fields this bridge would drop.
func writeManifestData(dir string, data []byte, overwrite bool) error {
	root, err := OpenRoot(dir, overwrite)
	if err != nil {
		return err
	}
	defer root.Close()
	file, _, err := WriteDataRoot(root, data, overwrite)
	if file != nil {
		file.Close()
	}
	return err
}

// OpenRoot pins the manifest folder. Overwriting historically creates a
// missing folder; exclusive creation requires the caller to have created it.
func OpenRoot(dir string, overwrite bool) (*os.Root, error) {
	if overwrite {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	return os.OpenRoot(dir)
}

// WriteDataRoot reads and publishes through one pinned folder handle.
// The returned file retains the published inode until commit or rollback, so
// removing and replacing it cannot recycle its identity while we own it.
func WriteDataRoot(root *os.Root, data []byte, overwrite bool) (*os.File, fs.FileInfo, error) {
	path := filepath.Join(root.Name(), File)
	if prev, err := fsx.ReadBrainFileRoot(root, File); overwrite && err == nil {
		var v struct {
			Version int `json:"version"`
		}
		if json.Unmarshal(prev, &v) == nil {
			if err := checkManifestVersion(v.Version); err != nil {
				return nil, nil, fmt.Errorf("%s: %w, so it is left as it is", path, err)
			}
		}
	}
	var f *os.File
	var name string
	for {
		name = ".brain.json." + rand.Text() + ".tmp"
		var err error
		f, err = root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		break
	}
	defer root.Remove(name)
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		return nil, nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		return nil, nil, err
	}
	if err := f.Sync(); err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	// Keep a read handle before closing the writer. A failed write/sync/close
	// must leave no partial manifest at the published name.
	retained, err := fsx.OpenInFolder(root, name, os.O_RDONLY, 0)
	if err != nil {
		return nil, nil, err
	}
	published := false
	defer func() {
		if !published {
			retained.Close()
		}
	}()
	retainedInfo, err := retained.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !os.SameFile(info, retainedInfo) {
		return nil, nil, fmt.Errorf("%s changed while being written", path)
	}
	if err := f.Close(); err != nil {
		return nil, nil, err
	}
	if overwrite {
		err = root.Rename(name, File)
	} else {
		// Link publishes a complete file without replacing a raced-in one.
		err = root.Link(name, File)
		if errors.Is(err, fs.ErrExist) {
			err = ErrExists
		}
	}
	if err != nil {
		return nil, nil, err
	}
	published = true
	return retained, info, nil
}

// Slugify turns a folder or display name into a brain id candidate.
func Slugify(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case r == '-' || r == '_' || r == ' ' || r == '.':
			if !dash && b.Len() > 0 {
				b.WriteRune('-')
				dash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 40 {
		out = strings.Trim(out[:40], "-")
	}
	if out == "" {
		out = "brain"
	}
	return out
}

// Spec is a brain ready to run.
type Spec struct {
	Manifest Manifest
	Dir      string // absolute, symlinks resolved
	// Path is the folder as configured, ~ expanded. The sandbox profiles
	// cover it as well as Dir, which the brain runs in: a symlink on the
	// way to the folder, such as ~/assistant on another volume, is one a
	// brain could swap for its own and so move another brain's folder.
	Path string
	// PromptFile is the prompt file relative to Dir. The bridge reads it
	// through the brain's open folder, which stops a brain from pointing it
	// at ~/.ssh with a symlink; checking the path here would not, as the
	// brain can plant one at any time after.
	PromptFile string
	// Entry is the spec's index in brain_dirs, which its issues carry.
	Entry int `json:"-"`
}

// validEfforts are the values brain_effort and a brain's effort take, ""
// being the CLI's default. Like the other sets of values a setting takes
// (validGitConfigs, validQueueModes, validTriggerMatches, validObserve,
// validApprovals,
// waLevels), it is what the schemas in docs/schemas list for the setting,
// which TestSchemaEnumsAreTheBridgesValues checks.
var validEfforts = map[string]bool{"": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true}

// What a brain does with untagged group messages, the ones nobody
// addressed to it (Inbound.Silent): Manifest.Observe. Either way the
// message goes into the brain's history first, and nothing is ever sent
// back for it.
const (
	// ObserveHistory, the default, keeps them in the history only. The
	// next run in that chat reads them there, which is all most brains
	// need, and chatter costs no run and holds up nobody's request.
	ObserveHistory = "history"
	// ObserveRun also gives each one an observe-only run, for a brain that
	// keeps notes on what it reads. Each costs a full Claude run, with
	// tools, on text anyone in the group may have written.
	ObserveRun = "run"
)

// validObserve are the values brain.json may give observe.
var validObserve = map[string]bool{"": true, ObserveHistory: true, ObserveRun: true}

// Whether a brain's request_approval asks the owner: Manifest.Approvals.
const (
	// ApprovalsAsk, the default, puts a poll in the owner's chat and waits
	// for the vote.
	ApprovalsAsk = "ask"
	// ApprovalsAuto answers approved at once, recorded as approved by
	// "auto": the owner trusts the brain to act without asking. Lockdown,
	// the run's risk budget, policy.max_pending_irreversible and
	// observe-only runs still hold.
	ApprovalsAuto = "auto"
)

// validApprovals are the values brain.json may give approvals.
var validApprovals = map[string]bool{"": true, ApprovalsAsk: true, ApprovalsAuto: true}

// Where a brain's unasked news goes: Manifest.Notifications.
const (
	// NotificationsApp, the default, puts it in the app's Updates tab.
	NotificationsApp = "app"
	// NotificationsWhatsApp sends it to the owner's WhatsApp chat.
	NotificationsWhatsApp = "whatsapp"
)

// validNotifications are the values brain.json may give notifications.
var validNotifications = map[string]bool{"": true, NotificationsApp: true, NotificationsWhatsApp: true}

// ValidNotifications reports whether mode is a supported notifications setting.
func ValidNotifications(mode string) bool { return validNotifications[mode] }

// NotificationsModes returns the accepted settings, including the unset value.
func NotificationsModes() []string { return slices.Sorted(maps.Keys(validNotifications)) }

// NotifiesInApp reports whether the brain's unasked news goes to the
// app's Updates tab rather than WhatsApp.
func (m Manifest) NotifiesInApp() bool { return m.Notifications != NotificationsWhatsApp }

// Whether a brain keeps a live Claude Code session: Manifest.LiveSession.
const (
	// LiveSessionOff, the default, runs `claude -p` per message.
	LiveSessionOff = "off"
	// LiveSessionOwnerDM wakes one long-running session with the messages
	// the owner writes in a direct chat; every other message (groups,
	// other senders, scheduled agents, delegated tasks) runs `claude -p`
	// as before, and so does one the session cannot take.
	LiveSessionOwnerDM = "owner_dm"
)

// validLiveSession are the values brain.json may give live_session.
var validLiveSession = map[string]bool{"": true, LiveSessionOff: true, LiveSessionOwnerDM: true}

// ValidLiveSession reports whether mode is a supported live_session setting.
func ValidLiveSession(mode string) bool { return validLiveSession[mode] }

// LiveSessionModes returns the accepted settings, including the unset value.
func LiveSessionModes() []string { return slices.Sorted(maps.Keys(validLiveSession)) }

// ValidID reports whether id is the stable slug accepted for a brain.
func ValidID(id string) bool { return brainIDRe.MatchString(id) }

// ValidEffort reports whether effort is an accepted CLI effort setting.
func ValidEffort(effort string) bool { return validEfforts[effort] }

// Efforts returns the accepted settings, including the unset value, in order.
func Efforts() []string { return slices.Sorted(maps.Keys(validEfforts)) }

// ValidObserve reports whether mode is a supported untagged-message policy.
func ValidObserve(mode string) bool { return validObserve[mode] }

// ObserveModes returns the accepted settings, including the unset value.
func ObserveModes() []string { return slices.Sorted(maps.Keys(validObserve)) }

// ValidApprovals reports whether mode is a supported approvals setting.
func ValidApprovals(mode string) bool { return validApprovals[mode] }

// ApprovalsModes returns the accepted settings, including the unset value.
func ApprovalsModes() []string { return slices.Sorted(maps.Keys(validApprovals)) }

// AutoApproves reports whether the brain's request_approval answers
// approved without asking the owner.
func (m Manifest) AutoApproves() bool { return m.Approvals == ApprovalsAuto }
