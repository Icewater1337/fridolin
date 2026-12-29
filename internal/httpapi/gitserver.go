package httpapi

import (
	"context"
	"net/http"
)

// GitServerAPI serves the dashboard's Git page (docs/GITSERVER.md). Each
// change answers the page's data as it is after it. git clients do not
// come here but to /git/ (Deps.Git).
type GitServerAPI struct {
	View func(context.Context) (any, error)
	// Set turns the server on or off and sets the checks.
	Set func(ctx context.Context, req GitServerRequest) (any, error)
	// Projects are what the GitHub and GitLab connections could link.
	Projects func(context.Context) (any, error)

	AddRepo    func(ctx context.Context, req GitRepoRequest) (any, error)
	UpdateRepo func(ctx context.Context, name string, req GitRepoRequest) (any, error)
	RemoveRepo func(ctx context.Context, name string) (any, error)
	Sync       func(ctx context.Context, name string) (any, error)
	Resolve    func(ctx context.Context, name string, req GitResolveRequest) (any, error)

	// AddToken answers the token itself, this once.
	AddToken    func(ctx context.Context, req GitTokenRequest) (any, error)
	RemoveToken func(ctx context.Context, id string) (any, error)
	Move        func(ctx context.Context, req GitMoveRequest) (any, error)
}

// GitServerRequest is the body of PUT /api/git; what is left out stays.
type GitServerRequest struct {
	Enabled *bool     `json:"enabled"`
	Emails  *[]string `json:"emails"`
	Words   *[]string `json:"words"`
}

// GitRepoRequest is the body of POST /api/git/repos, where Name may be
// left out for a linked one, and of PUT /api/git/repos/{name}, where what
// is left out stays.
type GitRepoRequest struct {
	Name        string  `json:"name"`
	Description *string `json:"description"`
	// Origin links it; one without a kind unlinks it.
	Origin      *GitOriginRequest `json:"origin"`
	Keep        *[]string         `json:"keep"`
	AllowEmails *[]string         `json:"allow_emails"`
	SecretsOK   *bool             `json:"secrets_ok"`
	Backup      string            `json:"backup"`
}

// GitOriginRequest names a project on github or gitlab.
type GitOriginRequest struct {
	Kind    string `json:"kind"`
	Project string `json:"project"`
}

// GitResolveRequest ends a conflict on Ref: How is theirs or branch.
type GitResolveRequest struct {
	Ref string `json:"ref"`
	How string `json:"how"`
}

// GitTokenRequest is the body of POST /api/git/tokens; no Repos is all.
type GitTokenRequest struct {
	Name  string   `json:"name"`
	Repos []string `json:"repos"`
	Write bool     `json:"write"`
}

// GitMoveRequest moves the repositories to node To, "" for the core.
type GitMoveRequest struct {
	To string `json:"to"`
	// FromCopies takes the backup copies, for a machine that is gone.
	FromCopies bool `json:"from_copies"`
}

// Register adds the routes.
func (a *GitServerAPI) Register(mux *http.ServeMux) {
	answer := func(w http.ResponseWriter, out any, err error) {
		if err != nil {
			writeStatusErr(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, out)
	}
	mux.HandleFunc("GET /api/git", func(w http.ResponseWriter, r *http.Request) {
		out, err := a.View(r.Context())
		if err != nil {
			writeStatusErr(w, err)
			return
		}
		WriteJSONIfChanged(w, r, out)
	})
	mux.HandleFunc("GET /api/git/projects", func(w http.ResponseWriter, r *http.Request) {
		out, err := a.Projects(r.Context())
		answer(w, out, err)
	})
	mux.HandleFunc("PUT /api/git", gitBody(answer, func(r *http.Request, req GitServerRequest) (any, error) { return a.Set(r.Context(), req) }))
	mux.HandleFunc("POST /api/git/repos", gitBody(answer, func(r *http.Request, req GitRepoRequest) (any, error) { return a.AddRepo(r.Context(), req) }))
	mux.HandleFunc("PUT /api/git/repos/{name}", gitBody(answer, func(r *http.Request, req GitRepoRequest) (any, error) {
		return a.UpdateRepo(r.Context(), r.PathValue("name"), req)
	}))
	mux.HandleFunc("DELETE /api/git/repos/{name}", func(w http.ResponseWriter, r *http.Request) {
		out, err := a.RemoveRepo(r.Context(), r.PathValue("name"))
		answer(w, out, err)
	})
	mux.HandleFunc("POST /api/git/repos/{name}/sync", func(w http.ResponseWriter, r *http.Request) {
		out, err := a.Sync(r.Context(), r.PathValue("name"))
		answer(w, out, err)
	})
	mux.HandleFunc("POST /api/git/repos/{name}/resolve", gitBody(answer, func(r *http.Request, req GitResolveRequest) (any, error) {
		return a.Resolve(r.Context(), r.PathValue("name"), req)
	}))
	mux.HandleFunc("POST /api/git/tokens", gitBody(answer, func(r *http.Request, req GitTokenRequest) (any, error) { return a.AddToken(r.Context(), req) }))
	mux.HandleFunc("DELETE /api/git/tokens/{id}", func(w http.ResponseWriter, r *http.Request) {
		out, err := a.RemoveToken(r.Context(), r.PathValue("id"))
		answer(w, out, err)
	})
	mux.HandleFunc("POST /api/git/move", gitBody(answer, func(r *http.Request, req GitMoveRequest) (any, error) { return a.Move(r.Context(), req) }))
}

// gitBody is a handler that reads a T and answers what f makes of it.
func gitBody[T any](answer func(http.ResponseWriter, any, error), f func(*http.Request, T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req T
		if err := DecodeJSON(r, &req); err != nil {
			WriteErr(w, http.StatusBadRequest, err.Error())
			return
		}
		out, err := f(r, req)
		answer(w, out, err)
	}
}
