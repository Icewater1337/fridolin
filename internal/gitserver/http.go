package gitserver

import (
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/gitrepo"
)

// Prefix is where the server is on the core's addresses.
const Prefix = "/git/"

// clientIdle is how long a git client may send nothing in the middle of
// what it sends.
const clientIdle = 5 * time.Minute

// access is what a request may do.
type access struct {
	who   string
	repos []string // nil for all
	write bool
}

func (a access) sees(repo string) bool { return a.repos == nil || slices.Contains(a.repos, repo) }

// instancePrefix begins the token of a FrIDE instance: which instance, and
// a proof that this core made it. What it opens is looked up each time.
const instancePrefix = tokenPrefix + "i_"

// InstanceToken is the token instance id signs in with. It is the same
// each time, so that starting an instance again changes nothing.
func (s *Service) InstanceToken(id string) string {
	return instancePrefix + hex.EncodeToString([]byte(id)) + "_" + s.proof(id)
}

func (s *Service) proof(id string) string {
	m := hmac.New(sha256.New, s.o.Key)
	m.Write([]byte("instance " + id))
	return hex.EncodeToString(m.Sum(nil))
}

// signIn is what token opens.
func (s *Service) signIn(st State, token string) (access, bool) {
	if rest, ok := strings.CutPrefix(token, instancePrefix); ok {
		enc, proof, _ := strings.Cut(rest, "_")
		id, err := hex.DecodeString(enc)
		if err != nil || len(s.o.Key) == 0 || !hmac.Equal([]byte(proof), []byte(s.proof(string(id)))) {
			return access{}, false
		}
		urls, ok := s.o.InstanceRepos(string(id))
		if !ok {
			return access{}, false
		}
		a := access{who: "the FrIDE instance " + string(id), repos: []string{}, write: true}
		for _, u := range urls {
			if r := st.repoFor(s.o.Address(), u); r != nil {
				a.repos = append(a.repos, r.Name)
			}
		}
		return a, true
	}
	h := tokenHash(token)
	for _, t := range st.Tokens {
		// Of a random token's hash, a comparison's time tells nothing.
		if t.Hash != h {
			continue
		}
		s.used(t)
		return access{who: t.Name, repos: t.Repos, write: t.Write}, true
	}
	return access{}, false
}

// used notes that t was, once an hour.
func (s *Service) used(t Token) {
	now := s.o.Now().UTC().Truncate(time.Second)
	if now.Sub(t.LastUsed) < time.Hour {
		return
	}
	if err := s.change(func(st *State) error {
		for i := range st.Tokens {
			if st.Tokens[i].ID == t.ID {
				st.Tokens[i].LastUsed = now
			}
		}
		return nil
	}); err != nil {
		s.o.Logf("git server: %v", err)
	}
}

// ServeHTTP speaks git's smart HTTP protocol below Prefix.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name, op, ok := route(r)
	st := s.State()
	if !ok || !st.Enabled {
		// git shows a plain text answer to whoever ran it.
		http.Error(w, "There is no git repository at this address.", http.StatusNotFound)
		return
	}
	_, token, _ := r.BasicAuth()
	a, ok := s.signIn(st, token)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Basic realm="Fridolin's git server", charset="UTF-8"`)
		http.Error(w, "Sign in with an access token from the dashboard's Git page as the password.", http.StatusUnauthorized)
		return
	}
	repo := st.repo(name)
	if repo == nil || !a.sees(name) {
		http.Error(w, "There is no repository "+name+", or this token does not open it.", http.StatusNotFound)
		return
	}
	if op.Service == gitrepo.ReceivePack {
		if !a.write {
			http.Error(w, "This token may only read.", http.StatusForbidden)
			return
		}
		if s.o.Locked() {
			http.Error(w, errLocked.Error(), http.StatusServiceUnavailable)
			return
		}
		if !s.moving.TryRLock() {
			http.Error(w, errMoving.Error(), http.StatusServiceUnavailable)
			return
		}
		defer s.moving.RUnlock()
	}
	h, err := s.host()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	op.Spec = s.spec(r.Context(), st, *repo)
	s.answer(w, r, h, op, a)
}

// route is the repository and the operation a request asks for.
func route(r *http.Request) (string, gitrepo.Op, bool) {
	op := gitrepo.Op{Protocol: r.Header.Get("Git-Protocol")}
	name, what, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, Prefix), "/")
	name = strings.TrimSuffix(name, ".git")
	if !ok || gitrepo.CheckName(name) != nil {
		return "", op, false
	}
	switch {
	case what == "info/refs" && r.Method == http.MethodGet:
		op.Kind, op.Service = gitrepo.OpAdvertise, r.URL.Query().Get("service")
	case r.Method == http.MethodPost:
		op.Kind, op.Service = gitrepo.OpServe, what
		// No page in a browser can send this type to another site.
		if r.Header.Get("Content-Type") != "application/x-"+what+"-request" {
			return "", op, false
		}
	default:
		return "", op, false
	}
	return name, op, op.Service == gitrepo.UploadPack || op.Service == gitrepo.ReceivePack
}

// answer runs op between the request and its answer.
func (s *Service) answer(w http.ResponseWriter, r *http.Request, h Host, op gitrepo.Op, a access) {
	rc := http.NewResponseController(w)
	// A push may take long to send, and longer to go on to the original,
	// than the server gives a request (httpapi.NewServer). A deadline that
	// passes while the answer is on its way would end the request.
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.EnableFullDuplex()
	in := io.Reader(&patient{r: r.Body, rc: rc})
	if r.Header.Get("Content-Encoding") == "gzip" {
		z, err := gzip.NewReader(in)
		if err != nil {
			http.Error(w, "The request's body is not gzip.", http.StatusBadRequest)
			return
		}
		in = z
	}
	kind := "result"
	first := ""
	if op.Kind == gitrepo.OpAdvertise {
		kind, in = "advertisement", nil
		if !strings.Contains(op.Protocol, "version=2") || op.Service == gitrepo.ReceivePack {
			first = pktLine("# service="+op.Service+"\n") + "0000"
		}
	}
	w.Header().Set("Content-Type", "application/x-"+op.Service+"-"+kind)
	w.Header().Set("Cache-Control", "no-store")
	out := &flusher{w: w, rc: rc, first: first}
	res, err := h.Do(r.Context(), op, in, out)
	if len(res.Updates) > 0 {
		if s.o.Pushed != nil {
			s.o.Pushed(Push{Repo: op.Spec.Name, Who: a.who, Updates: res.Updates})
		}
		s.background(op.Spec.Name) // the page shows it at once
	}
	if err == nil {
		// Nothing to say is an answer too, such as to a push of nothing.
		_, _ = out.Write(nil)
		return
	}
	if !errors.Is(err, context.Canceled) {
		s.o.Logf("git server: %s of %s for %s: %v", op.Service, op.Spec.Name, a.who, err)
	}
	if out.began {
		// Too late for a status: the client sees the answer break off.
		panic(http.ErrAbortHandler)
	}
	status := http.StatusInternalServerError
	switch gitrepo.AsError(err).Code {
	case gitrepo.CodeNotFound:
		status = http.StatusNotFound
	case CodeOffline:
		status = http.StatusServiceUnavailable
	}
	w.Header().Del("Content-Type")
	http.Error(w, "Fridolin's git server: "+gitrepo.AsError(err).Msg, status)
}

// pktLine is s as git frames it.
func pktLine(s string) string {
	const hexDigits = "0123456789abcdef"
	n := len(s) + 4
	return string([]byte{hexDigits[n>>12&15], hexDigits[n>>8&15], hexDigits[n>>4&15], hexDigits[n&15]}) + s
}

// patient reads a request's body for as long as it keeps coming.
type patient struct {
	r  io.Reader
	rc *http.ResponseController
}

func (p *patient) Read(b []byte) (int, error) {
	_ = p.rc.SetReadDeadline(time.Now().Add(clientIdle))
	n, err := p.r.Read(b)
	if err != nil {
		_ = p.rc.SetReadDeadline(time.Time{})
	}
	return n, err
}

// flusher sends each piece on at once: git shows progress as it comes.
type flusher struct {
	w     io.Writer
	rc    *http.ResponseController
	first string
	began bool
}

func (f *flusher) Write(p []byte) (int, error) {
	if !f.began {
		f.began = true
		if f.first != "" {
			if _, err := io.WriteString(f.w, f.first); err != nil {
				return 0, err
			}
		}
	}
	n, err := f.w.Write(p)
	if err == nil {
		err = f.rc.Flush()
	}
	return n, err
}
