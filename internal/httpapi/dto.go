package httpapi

import (
	config "github.com/Icewater1337/fridolin/internal/config"
	google "github.com/Icewater1337/fridolin/internal/google"
	site "github.com/Icewater1337/fridolin/internal/site"
	time "time"
)

type DirectoryEntry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	IsBrain bool   `json:"is_brain"`
	IsGit   bool   `json:"is_git"`
}

// Response fields keep the original map encoder order and required keys.
type AuthURLResponse struct {
	AuthURL string `json:"auth_url"`
}

// BackupConnectResponse starts a Drive sign-in: the dashboard sends the
// browser to AuthURL, Google's consent page.
type BackupConnectResponse struct {
	AuthURL string `json:"auth_url"`
	Status  string `json:"status"`
}

type BackupVersionsResponse struct {
	Brain    string   `json:"brain"`
	Versions []string `json:"versions"`
}

type BrainCreatedResponse struct {
	Created []string `json:"created"`
	ID      string   `json:"id"`
	Path    string   `json:"path"`
}

type BuilderProposalResponse struct {
	Changes  any `json:"changes"`
	Proposal any `json:"proposal"`
}

type BuilderSyncResponse struct {
	Result string `json:"result"`
}

type BuildersResponse struct {
	Brains []BuilderRow `json:"brains"`
}

type CalendarBusyResponse struct {
	Busy      []google.BusySlot `json:"busy"`
	Calendars []string          `json:"calendars"`
}

type CalendarCreatedResponse struct {
	Created google.CalendarEvent `json:"created"`
}

type CalendarDeletedResponse struct {
	Deleted string `json:"deleted"`
}

type CalendarDisconnectedResponse struct {
	Note    string `json:"note"`
	Revoked bool   `json:"revoked"`
	Status  string `json:"status"`
}

type CalendarListResponse struct {
	Calendars  []CalendarChoice `json:"calendars"`
	Restricted bool             `json:"restricted"`
}

type ChatAllowedResponse struct {
	Entry  string `json:"entry"`
	Status string `json:"status"`
}

type ChatMembersResponse struct {
	Members []string `json:"members"`
	Status  string   `json:"status"`
}

type ChatRevokedResponse struct {
	Removed []string `json:"removed"`
	Status  string   `json:"status"`
}

type ConfigResponse struct {
	Config    *config.File `json:"config"`
	Effective *config.File `json:"effective"`
	ETag      string       `json:"etag"`
	Path      string       `json:"path"`
}

type ConfigSavedResponse struct {
	ETag            string   `json:"etag"`
	RestartRequired []string `json:"restart_required"`
}

type DeployKeyAddedResponse struct {
	Ok   bool   `json:"ok"`
	Repo string `json:"repo"`
}

type DeployKeyResponse struct {
	DeployKey string `json:"deploy_key"`
}

type DevIgnoredResponse struct {
	Reason string `json:"reason"`
	Status string `json:"status"`
}

type DirectoryResponse struct {
	Entries []DirectoryEntry `json:"entries"`
	Home    string           `json:"home"`
	Parent  string           `json:"parent"`
	Path    string           `json:"path"`
}

type ErrorResponse struct {
	Error string `json:"error"`
}

type GoogleClientSavedResponse struct {
	Note   string `json:"note"`
	Status string `json:"status"`
	Type   string `json:"type"`
}

type IngestAcceptedResponse struct {
	JID    string `json:"jid"`
	Status string `json:"status"`
}

type LoginCodeResponse struct {
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expires_at"`
	// URL is the sign-in link on the tailnet, for a code asked with
	// ?tailnet=1, else "".
	URL string `json:"url"`
}

type OKResponse struct {
	Ok bool `json:"ok"`
}

type OperationResponse struct {
	Status string `json:"status"`
}

type PickerCancelledResponse struct {
	Cancelled bool `json:"cancelled"`
}

type PickerCapabilitiesResponse struct {
	Home   string `json:"home"`
	Picker string `json:"picker"`
}

type PickerPathResponse struct {
	Path string `json:"path"`
}

type PollsResponse struct {
	Count int `json:"count"`
	Polls any `json:"polls"`
}

type QRCodeResponse struct {
	CreatedAt time.Time `json:"created_at"`
	DataURL   string    `json:"data_url"`
}

type RepositoryCreatedResponse struct {
	URL string `json:"url"`
}

type RestoreStartedResponse struct {
	Status string `json:"status"`
	Target string `json:"target"`
}

type RunStoppedResponse struct {
	Stopped bool `json:"stopped"`
}

type SignInResponse struct {
	Binding string `json:"binding"`
	Status  string `json:"status"`
}

type SiteProposalsResponse struct {
	Proposals []site.ProposalSnapshot `json:"proposals"`
}

type SiteRolesResponse struct {
	RoleBrains  map[string][]string `json:"role_brains"`
	RoleUploads map[string][]string `json:"role_uploads"`
	Roles       []string            `json:"roles"`
}

type SiteSecretsResponse struct {
	Modules []site.SiteModuleSecrets `json:"modules"`
}

type SiteUsersResponse struct {
	Roles []string        `json:"roles"`
	Users []site.SiteUser `json:"users"`
}

// Optional fields preserve whether the former response map contained a key.
type SendResponse struct {
	OTPRequest string `json:"otp_request,omitempty"`
	Status     string `json:"status"`
	// Updates is true when the message went to the app's Updates tab
	// instead of the owner's WhatsApp chat.
	Updates bool `json:"updates,omitempty"`
}

// OTPCodeResponse is the answer of POST /otp/take: the hand-off of a code
// the OTP guard caught, with the keys of <data_dir>/otp/<brain>.json.
type OTPCodeResponse struct {
	Brain           string `json:"brain"`
	Chat            string `json:"chat"`
	Sender          string `json:"sender"`
	Code            string `json:"code"`
	Typed           string `json:"typed"`
	Received        string `json:"received"`
	ReceivedUnixMS  int64  `json:"received_unix_ms"`
	Request         string `json:"request"`
	RequestedUnixMS int64  `json:"requested_unix_ms"`
	ExpiresUnixMS   int64  `json:"expires_unix_ms"`
}
type RotateTokenResponse struct {
	Binding *string `json:"binding,omitempty"`
	Status  string  `json:"status"`
}

// GoogleClientResponse is the client sign-ins use (Source says which: the
// one pasted under Settings, or the build's built-in one), and what the
// setup steps need: the redirect and the scopes to add.
type GoogleClientResponse struct {
	// Builtin says this build carries a built-in client, used or not.
	Builtin      bool     `json:"builtin"`
	ClientIDHint *string  `json:"client_id_hint,omitempty"`
	Configured   bool     `json:"configured"`
	RedirectURI  string   `json:"redirect_uri"`
	Scopes       []string `json:"scopes"`
	Source       *string  `json:"source,omitempty"`
	Type         *string  `json:"type,omitempty"`
}

// CalendarHealthResponse is GET /api/calendar/health.
type CalendarHealthResponse struct {
	Brains []CalendarHealthRow `json:"brains"`
}

// CalendarHealthRow is one connected brain's calendar grant.
type CalendarHealthRow struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	google.GrantHealth
}

// GoogleCallbackResponse is where the dashboard goes after a pasted
// sign-in address was taken.
type GoogleCallbackResponse struct {
	Redirect string `json:"redirect"`
}

// Builder responses retain optional keys even when their values are empty.
type BuilderRow struct {
	Builder bool               `json:"builder"`
	ID      string             `json:"id"`
	Name    string             `json:"name"`
	Preview *map[string]string `json:"preview,omitempty"`
}
type BuildChatResponse struct {
	Activity []string            `json:"activity"`
	Messages []site.BuildMessage `json:"messages"`
	Preview  *map[string]string  `json:"preview,omitempty"`
	Proposal *site.SiteProposal  `json:"proposal,omitempty"`
	Queued   int                 `json:"queued"`
	Running  bool                `json:"running"`
	Thread   int                 `json:"thread"`
}
