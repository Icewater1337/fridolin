package gitserver

import (
	"time"

	"github.com/Icewater1337/fridolin/internal/gitrepo"
)

// View is the Git page's data (web/types/api.d.ts, GitServer).
type View struct {
	Enabled bool   `json:"enabled"`
	Address string `json:"address"`
	// Host is the node that holds the repositories, "" for the core.
	Host       string       `json:"host"`
	HostName   string       `json:"host_name"`
	HostOnline bool         `json:"host_online"`
	HostError  string       `json:"host_error,omitempty"`
	Hosts      []HostChoice `json:"hosts"`
	Moving     *Moving      `json:"moving,omitempty"`
	// MoveEnd is how the last move ended.
	MoveEnd string `json:"move_end,omitempty"`
	// MachineTarget says whether a copy for the machines alone reaches one.
	MachineTarget bool        `json:"machine_target"`
	Emails        []string    `json:"emails"`
	Words         []string    `json:"words"`
	Repos         []RepoView  `json:"repos"`
	Tokens        []TokenView `json:"tokens"`
}

// HostChoice is a node on the page's list of machines.
type HostChoice struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Online bool   `json:"online"`
	// Why it cannot hold the repositories, "" when it can.
	Why string `json:"why,omitempty"`
}

// RepoView is one repository on the page.
type RepoView struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	URL         string   `json:"url"`
	Origin      *Origin  `json:"origin,omitempty"`
	Keep        []string `json:"keep"`
	AllowEmails []string `json:"allow_emails"`
	SecretsOK   bool     `json:"secrets_ok"`
	Backup      string   `json:"backup"`
	Copy        *Copy    `json:"copy,omitempty"`
	CopyError   string   `json:"copy_error,omitempty"`

	Branches int       `json:"branches"`
	Tags     int       `json:"tags"`
	Bytes    int64     `json:"bytes"`
	Head     string    `json:"head"`
	Last     time.Time `json:"last,omitzero"`
	// Busy is what is going on with it now, Missing why its host does not
	// have it, Error why the last exchange failed.
	Busy    string              `json:"busy,omitempty"`
	Missing string              `json:"missing,omitempty"`
	Error   string              `json:"error,omitempty"`
	Sync    *gitrepo.SyncResult `json:"sync,omitempty"`
}

// TokenView is a token without its hash.
type TokenView struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Repos    []string  `json:"repos"`
	Write    bool      `json:"write"`
	Created  time.Time `json:"created"`
	LastUsed time.Time `json:"last_used,omitzero"`
}

// View is the server as the page shows it.
func (s *Service) View() View {
	address, hosts, machine := s.o.Address(), s.o.Hosts(), s.o.MachineTarget()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state.clone()
	v := View{Enabled: st.Enabled, Address: address, Host: st.Host, HostName: s.hostName(st.Host), HostOnline: st.Host == "" || s.o.Online(st.Host), HostError: s.infoErr,
		Hosts: append([]HostChoice{}, hosts...), MoveEnd: s.moveEnd, MachineTarget: machine, Emails: list(st.Emails), Words: list(st.Words), Repos: []RepoView{}, Tokens: []TokenView{}}
	if s.broken != nil {
		v.HostError = s.broken.Error()
	}
	if s.mv != nil {
		m := *s.mv
		v.Moving = &m
	}
	for _, r := range st.Repos {
		rv := RepoView{Name: r.Name, Description: r.Description, Origin: r.Origin, Keep: list(r.Keep), AllowEmails: list(r.AllowEmails), SecretsOK: r.SecretsOK, Backup: r.Backup, Copy: r.Copy, Head: r.Head}
		if address != "" {
			rv.URL = address + r.Name + ".git"
		}
		if i, ok := s.infos[r.Name]; ok {
			rv.Branches, rv.Tags, rv.Bytes, rv.Head, rv.Last = i.Branches, i.Tags, i.Bytes, i.Head, i.Last
		}
		if l := s.live[r.Name]; l != nil {
			rv.Busy, rv.Missing, rv.Error, rv.CopyError, rv.Sync = l.busy, l.missing, l.err, l.copyErr, l.last
		}
		v.Repos = append(v.Repos, rv)
	}
	for _, t := range st.Tokens {
		v.Tokens = append(v.Tokens, TokenView{ID: t.ID, Name: t.Name, Repos: list(t.Repos), Write: t.Write, Created: t.Created, LastUsed: t.LastUsed})
	}
	return v
}

// list is l, never null in JSON.
func list(l []string) []string { return append([]string{}, l...) }
