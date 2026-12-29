package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fridolin/internal/apperr"
	"github.com/Icewater1337/fridolin/internal/audit"
	"github.com/Icewater1337/fridolin/internal/fsx"
	"github.com/Icewater1337/fridolin/internal/gitident"
	"github.com/Icewater1337/fridolin/internal/gitrepo"
	"github.com/Icewater1337/fridolin/internal/gitserver"
	"github.com/Icewater1337/fridolin/internal/httpapi"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
)

// The git server's place in the bridge (docs/GITSERVER.md): what
// internal/gitserver needs of the config, the nodes and the GitHub and
// GitLab connections, and the dashboard's Git page.

// gitKeyFile holds the key of the FrIDE instances' tokens. It is this
// machine's own: a core that moved makes new tokens, which the instances
// get with their next refresh.
const gitKeyFile = "git-server.key"

func gitServerKey(dir string) ([]byte, error) {
	path := filepath.Join(dir, gitKeyFile)
	data, err := os.ReadFile(path)
	if err == nil {
		key, derr := hex.DecodeString(strings.TrimSpace(string(data)))
		if derr == nil && len(key) == 32 {
			return key, nil
		}
		return nil, fmt.Errorf("%s holds no key", path)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return key, fsx.WriteFileAtomic(path, []byte(hex.EncodeToString(key)+"\n"), 0o600, false)
}

// gitSignIns keeps the originals' tokens while they last: every fetch asks
// for one.
type gitSignIns struct {
	b  *App
	mu sync.Mutex
	// github are the tokens by project.
	github map[string]gitSignIn
}

type gitSignIn struct {
	token string
	until time.Time
}

// gitTokenReuse is how long before its end a token is no longer handed
// out: a push may take that long.
const gitTokenReuse = 20 * time.Minute

func (g *gitSignIns) get(ctx context.Context, o gitserver.Origin) (user, token string, err error) {
	if o.Kind == gitserver.GitLab {
		c, ok, err := g.b.gitIDs.store.GitLab()
		switch {
		case err != nil:
			return "", "", err
		case !ok:
			return "", "", errors.New("GitLab is not connected (Integrations → GitLab)")
		case !strings.HasPrefix(o.URL, strings.TrimSuffix(c.BaseURL, "/")+"/"):
			// The token is the connection's alone.
			return "", "", fmt.Errorf("the GitLab connection is to %s now, not to where %s is", c.Host(), o.Project)
		}
		return "oauth2", c.Token, nil
	}
	const user0 = "x-access-token"
	key := strings.ToLower(o.Project)
	g.mu.Lock()
	have := g.github[key]
	g.mu.Unlock()
	if have.token != "" && time.Until(have.until) > gitTokenReuse {
		return user0, have.token, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tok, until, err := g.b.github.RepoToken(ctx, o.Project)
	if err != nil {
		if have.token != "" && time.Until(have.until) > time.Minute {
			return user0, have.token, nil // GitHub's API is away; its git may not be
		}
		return "", "", err
	}
	if !until.IsZero() {
		g.mu.Lock()
		g.github[key] = gitSignIn{tok, until}
		g.mu.Unlock()
	}
	return user0, tok, nil
}

// newGitServer makes the git server, off until the owner turns it on.
func newGitServer(b *App) *gitserver.Service {
	l := b.cfgs.Boot().Layout()
	key, err := gitServerKey(l.LocalSecrets())
	if err != nil {
		// Only the instances' tokens need it.
		log.Printf("git server: no key for the FrIDE instances' tokens: %v", err)
	}
	signIns := &gitSignIns{b: b, github: map[string]gitSignIn{}}
	return gitserver.New(gitserver.Options{
		Dir: l.Git(), MachineCopies: l.GitMachineCopies(), Key: key,
		Address: b.gitAddress,
		Local: func() (gitserver.Host, error) {
			return gitrepo.New(gitrepo.Options{Root: l.Git(), Logf: log.Printf})
		},
		Node: func(id string) gitserver.Host {
			return gitserver.NewNodeHost(func(ctx context.Context, method string, params, out any) error {
				return b.nodes.Call(ctx, id, method, params, out)
			})
		},
		Online:   b.nodes.Online,
		NodeName: b.nodeNameOf,
		Hosts:    b.gitHosts,
		MachineTarget: func() bool {
			for _, t := range b.cfgs.Get().Vault.Targets {
				if t.IncludeDataDir {
					return true
				}
			}
			return false
		},
		Approve: func(id string, on bool) error {
			_, err := b.nodes.ApproveGitHost(id, on)
			return err
		},
		SignIn: signIns.get,
		InstanceRepos: func(id string) ([]string, bool) {
			c, ok := b.cfgs.Get().Fride.Instances[id]
			return c.Repos, ok
		},
		Locked: b.locked,
		Pushed: b.auditGitPush,
		Tell: func(n gitserver.News) {
			if n.Failing != "" {
				b.tellOwner(outboundmsg.GitExchangeFailingNotice(n.Repo, n.Failing))
				return
			}
			b.tellOwner(outboundmsg.GitConflictNotice(n.Repo, n.Branch))
		},
		Logf: log.Printf,
	})
}

// gitAddress is where git clients find the server: the tailnet's address,
// else this machine's own.
func (b *App) gitAddress() string {
	if st := b.tailnetStatus(); st != nil && st.URL != "" {
		return st.URL + "git/"
	}
	return "http://" + b.listen + "/git/"
}

// gitStaysBehind says in a core move's report which repositories do not
// come along.
func (b *App) gitStaysBehind() []string {
	names := b.git.StaysBehind()
	if len(names) == 0 {
		return nil
	}
	return []string{"these git repositories are on the core and keep their copies out of its export, so they stay behind: " + strings.Join(names, ", ") +
		". Hold the repositories on a node first (Git page). One linked to an original is fetched from there again, without the branches that are only here"}
}

// nodeNameOf is what people call node id.
func (b *App) nodeNameOf(id string) string {
	if n, err := b.nodes.Registry().Get(id); err == nil && n.Name != "" {
		return n.Name
	}
	return id
}

// gitHosts are the nodes for the page's choice of a machine.
func (b *App) gitHosts() []gitserver.HostChoice {
	views, err := b.nodes.Views()
	if err != nil {
		return nil
	}
	var out []gitserver.HostChoice
	for _, v := range views {
		if v.Device != nodeproto.DeviceApproved {
			continue
		}
		h := gitserver.HostChoice{ID: v.ID, Name: v.Name, Online: v.Online}
		switch {
		case v.Declared.GitHost == nil:
			h.Why = "it does not offer it: it needs git 2.31 or newer and a current fridolin"
		case !v.Online:
			h.Why = "it is offline"
		}
		out = append(out, h)
	}
	return out
}

// auditGitPush keeps a push in the audit log, a line for each ref.
func (b *App) auditGitPush(p gitserver.Push) {
	short := func(oid string) string {
		if strings.Trim(oid, "0") == "" {
			return "nothing"
		}
		return oid[:min(len(oid), 10)]
	}
	for _, u := range p.Updates {
		where := map[string]string{gitrepo.SentOn: ", sent on to the original", gitrepo.Waiting: ", waiting for the original"}[u.Where]
		outcome := "ok"
		if u.Refused != "" {
			outcome = "refused: " + strings.Join(strings.Fields(u.Refused), " ")
		}
		b.audit.Append(audit.Entry{Kind: audit.GitPush, By: p.Who, ID: p.Repo, Detail: u.Ref + " from " + short(u.Old) + " to " + short(u.New) + where, Outcome: outcome})
	}
}

// gitProject is a project a repository can be linked to.
type gitProject struct {
	Kind    string `json:"kind"`
	Project string `json:"project"`
	// Linked is the repository that is linked to it already.
	Linked string `json:"linked,omitempty"`
}

// gitProjects is GET /api/git/projects.
type gitProjects struct {
	Projects []gitProject `json:"projects"`
	// GitHub and GitLab say why there are none from there.
	GitHub string `json:"github_error,omitempty"`
	GitLab string `json:"gitlab_error,omitempty"`
}

func (b *App) gitProjects(ctx context.Context) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	out := gitProjects{Projects: []gitProject{}}
	linked := map[string]string{}
	for _, r := range b.git.State().Repos {
		if r.Origin != nil {
			linked[r.Origin.Kind+" "+strings.ToLower(r.Origin.Project)] = r.Name
		}
	}
	add := func(kind, project string) {
		out.Projects = append(out.Projects, gitProject{Kind: kind, Project: project, Linked: linked[kind+" "+strings.ToLower(project)]})
	}
	st := b.github.Status(ctx)
	out.GitHub = st.Error
	if !st.Connected {
		out.GitHub = "no GitHub app is connected (Integrations → GitHub)"
	}
	for _, in := range st.Installations {
		for _, r := range in.Repos {
			add(gitserver.GitHub, r)
		}
	}
	c, ok, err := b.gitIDs.store.GitLab()
	if err != nil {
		return nil, err
	}
	if !ok {
		out.GitLab = "it is not connected (Integrations → GitLab)"
	} else {
		projects, err := gitident.Projects(ctx, b.gitIDs.client, c)
		if err != nil {
			out.GitLab = err.Error()
		}
		for _, p := range projects {
			add(gitserver.GitLab, p.Path)
		}
	}
	return out, nil
}

// gitOrigin is the original a request names, nil to unlink.
func (b *App) gitOrigin(req *httpapi.GitOriginRequest) (*gitserver.Origin, error) {
	if req == nil || req.Kind == "" {
		return nil, nil
	}
	o := &gitserver.Origin{Kind: req.Kind, Project: strings.Trim(strings.TrimSuffix(strings.TrimSpace(req.Project), ".git"), "/")}
	base := "https://github.com"
	if req.Kind == gitserver.GitLab {
		c, ok, err := b.gitIDs.store.GitLab()
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, apperr.New(apperr.Precondition, "GitLab is not connected: Integrations → GitLab")
		}
		base = strings.TrimSuffix(c.BaseURL, "/")
	}
	o.URL = base + "/" + o.Project + ".git"
	return o, nil
}

func (b *App) newGitServerAPI() *httpapi.GitServerAPI {
	s := b.git
	// done answers the page's data after a change, which it keeps in the
	// audit log.
	done := func(id, detail string, err error) (any, error) {
		if err != nil {
			return nil, err
		}
		b.audit.Append(audit.Entry{Kind: audit.GitServer, By: "dashboard", ID: id, Detail: detail, Outcome: "ok"})
		return s.View(), nil
	}
	return &httpapi.GitServerAPI{
		View:     func(context.Context) (any, error) { return s.View(), nil },
		Projects: b.gitProjects,
		Set: func(_ context.Context, req httpapi.GitServerRequest) (any, error) {
			var did []string
			if req.Emails != nil || req.Words != nil {
				st := s.State()
				if req.Emails != nil {
					st.Emails = *req.Emails
				}
				if req.Words != nil {
					st.Words = *req.Words
				}
				if err := s.SetChecks(st.Emails, st.Words); err != nil {
					return nil, err
				}
				did = append(did, "what must not reach an original")
			}
			if req.Enabled != nil {
				if err := s.SetEnabled(*req.Enabled); err != nil {
					return nil, err
				}
				did = append(did, map[bool]string{true: "on", false: "off"}[*req.Enabled])
			}
			return done("", strings.Join(did, ", "), nil)
		},
		AddRepo: func(ctx context.Context, req httpapi.GitRepoRequest) (any, error) {
			r := gitserver.Repo{Name: strings.TrimSpace(req.Name)}
			o, err := b.gitOrigin(req.Origin)
			if err != nil {
				return nil, err
			}
			r.Origin = o
			applyGitRepo(&r, req)
			detail := "added, only here"
			if o != nil {
				detail = "linked to " + o.URL
				if r.Name == "" {
					r.Name = gitserver.NameFor(o.Project)
				}
			}
			return done(r.Name, detail, s.AddRepo(ctx, r))
		},
		UpdateRepo: func(_ context.Context, name string, req httpapi.GitRepoRequest) (any, error) {
			o, err := b.gitOrigin(req.Origin)
			if err != nil {
				return nil, err
			}
			detail := "settings"
			err = s.UpdateRepo(name, func(r *gitserver.Repo) {
				if req.Origin != nil {
					if o != nil && o.Kind == gitserver.GitLab && (r.Origin == nil || r.Origin.Kind != gitserver.GitLab) && r.Backup == gitserver.BackupEverywhere {
						// As for one that is added linked, unless req says.
						r.Backup = gitserver.BackupMachines
					}
					r.Origin = o
					detail = "settings; unlinked"
					if o != nil {
						detail = "settings; linked to " + o.URL
					}
				}
				applyGitRepo(r, req)
			})
			return done(name, detail, err)
		},
		RemoveRepo: func(ctx context.Context, name string) (any, error) {
			return done(name, "removed; its machine keeps it in the trash for 30 days", s.RemoveRepo(ctx, name))
		},
		Sync: func(_ context.Context, name string) (any, error) {
			if err := s.SyncSoon(name); err != nil {
				return nil, err
			}
			return s.View(), nil
		},
		Resolve: func(ctx context.Context, name string, req httpapi.GitResolveRequest) (any, error) {
			return done(name, "conflict on "+req.Ref+" ended with "+req.How, s.Resolve(ctx, name, req.Ref, req.How))
		},
		AddToken: func(_ context.Context, req httpapi.GitTokenRequest) (any, error) {
			token, t, err := s.AddToken(req.Name, req.Repos, req.Write)
			view, err := done(t.ID, "access token for "+t.Name, err)
			if err != nil {
				return nil, err
			}
			return struct {
				Token string `json:"token"`
				Git   any    `json:"git"`
			}{token, view}, nil
		},
		RemoveToken: func(_ context.Context, id string) (any, error) {
			return done(id, "access token removed", s.RemoveToken(id))
		},
		Move: func(_ context.Context, req httpapi.GitMoveRequest) (any, error) {
			to := req.To
			if to != "" && !slices.ContainsFunc(b.gitHosts(), func(h gitserver.HostChoice) bool { return h.ID == to && h.Why == "" }) {
				return nil, apperr.New(apperr.Precondition, b.nodeNameOf(to)+" cannot hold the repositories now")
			}
			detail := "moving the repositories to " + b.gitHostName(to)
			if req.FromCopies {
				detail += ", from the backup copies"
			}
			return done(to, detail, s.Move(to, req.FromCopies))
		},
	}
}

func (b *App) gitHostName(id string) string {
	if id == "" {
		return "the core"
	}
	return b.nodeNameOf(id)
}

// applyGitRepo puts what req sets into r, but for its name and original.
func applyGitRepo(r *gitserver.Repo, req httpapi.GitRepoRequest) {
	trim := func(in []string) []string {
		var out []string
		for _, s := range in {
			if s = strings.TrimSpace(s); s != "" && !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
		return out
	}
	if req.Description != nil {
		r.Description = strings.TrimSpace(*req.Description)
	}
	if req.Keep != nil {
		r.Keep = trim(*req.Keep)
	}
	if req.AllowEmails != nil {
		r.AllowEmails = trim(*req.AllowEmails)
	}
	if req.SecretsOK != nil {
		r.SecretsOK = *req.SecretsOK
	}
	if req.Backup != "" {
		r.Backup = req.Backup
	}
}
