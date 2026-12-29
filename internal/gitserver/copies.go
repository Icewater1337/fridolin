package gitserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/apperr"
	"github.com/Icewater1337/fridolin/internal/gitrepo"
)

// The backup copies, and moving the repositories to another machine, which
// goes the same way: as one file each.

// CopyAll makes a copy of every repository that changed since its last one.
func (s *Service) CopyAll(ctx context.Context) {
	s.copies.Lock()
	defer s.copies.Unlock()
	s.look(ctx)
	s.mu.Lock()
	infos, st, stale := s.infos, s.state.clone(), s.infoErr != ""
	s.mu.Unlock()
	if stale {
		return // the host is away: the copies stay as they are
	}
	for _, r := range st.Repos {
		if ctx.Err() != nil {
			return
		}
		i, ok := infos[r.Name]
		if !ok || r.Backup == BackupOff {
			continue
		}
		if r.Copy != nil && r.Copy.Digest == i.Digest {
			if _, err := os.Stat(s.file(r)); err == nil || i.Digest == "" {
				continue
			}
		}
		err := s.copyOne(ctx, r, i)
		why := ""
		if err != nil {
			why = err.Error()
			s.o.Logf("git server: the backup copy of %s: %v", r.Name, err)
		}
		s.mu.Lock()
		s.liveOf(r.Name).copyErr = why
		s.mu.Unlock()
	}
}

// stopFor is how long a stop waits for the last copies.
const stopFor = 6 * time.Second

// Stop copies what was pushed since the last round while the core holds
// the repositories: a core that moves takes the copies along.
func (s *Service) Stop() {
	if st := s.State(); !st.Enabled || st.Host != "" || len(st.Repos) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), stopFor)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.CopyAll(ctx) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// StaysBehind are the repositories a move of the core to another machine
// leaves behind: the core holds them, and no export has their copy.
func (s *Service) StaysBehind() []string {
	st := s.State()
	if !st.Enabled || st.Host != "" {
		return nil
	}
	var out []string
	for _, r := range st.Repos {
		if r.Backup != BackupEverywhere {
			out = append(out, r.Name)
		}
	}
	return out
}

// sum counts and hashes what goes through it.
type sum struct {
	w io.Writer
	h hash.Hash
	n int64
}

func (s *sum) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	s.h.Write(p[:n])
	s.n += int64(n)
	return n, err
}

// copyOne makes r's copy; the one before stays until the new one is whole.
func (s *Service) copyOne(ctx context.Context, r Repo, i gitrepo.Info) error {
	h, err := s.host()
	if err != nil {
		return err
	}
	path := s.file(r)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".new-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	out := &sum{w: tmp, h: sha256.New()}
	res, err := h.Do(ctx, gitrepo.Op{Kind: gitrepo.OpBundle, Spec: gitrepo.Spec{Name: r.Name}}, nil, out)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if res.SHA256 != hex.EncodeToString(out.h.Sum(nil)) {
		return errors.New("what arrived is not what was sent")
	}
	return s.change(func(st *State) error {
		cur := st.repo(r.Name)
		if cur == nil || s.file(*cur) != path {
			return nil // removed, or set to another place, meanwhile
		}
		if res.Digest == "" {
			// An empty repository has no copy, and an old one would bring
			// back what was removed.
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		} else if err := os.Rename(tmp.Name(), path); err != nil {
			return err
		}
		cur.Copy = &Copy{Digest: res.Digest, At: s.o.Now().UTC().Truncate(time.Second), Bytes: out.n}
		if i.Head != "" {
			cur.Head = i.Head
		}
		return nil
	})
}

var errNoCopy = errors.New("there is no backup copy of it")

// putBack makes r on h from its copy. A linked repository without one is
// made empty, for the exchange to fill; one that lives only here is an
// error, unless it never had anything in it.
func (s *Service) putBack(ctx context.Context, h Host, r Repo, replace bool) error {
	op := gitrepo.Op{Kind: gitrepo.OpRestore, Replace: replace, Spec: gitrepo.Spec{Name: r.Name, DefaultBranch: r.Head}}
	want := ""
	var in io.Reader
	f, err := os.Open(s.file(r))
	switch {
	case err == nil:
		defer f.Close()
		in = f
		if r.Copy != nil {
			want = r.Copy.Digest
		}
	case r.Origin != nil || r.Copy != nil && r.Copy.Digest == "":
	default:
		return errNoCopy
	}
	res, err := h.Do(ctx, op, in, nil)
	if err == nil && want != "" && res.Digest != want {
		// Whole, but of another moment than noted: a snapshot put back
		// by hand, say. Better than none.
		s.o.Logf("git server: the copy of %s is not the one last noted", r.Name)
	}
	return err
}

// Moving is a move of the repositories to another machine.
type Moving struct {
	To    string    `json:"to"`
	Name  string    `json:"name"`
	Start time.Time `json:"start"`
	// Step is what it does now; Done of All repositories are there.
	Step string `json:"step"`
	Done int    `json:"done"`
	All  int    `json:"all"`
}

// Move takes the repositories to node to, "" for the core, in the
// background. fromCopies makes them there from the backup copies, for a
// machine that does not come back.
func (s *Service) Move(to string, fromCopies bool) error {
	if s.o.Locked() {
		return errLocked
	}
	st := s.State()
	if to == st.Host {
		return invalid("the repositories are on %s already", s.hostName(to))
	}
	s.mu.Lock()
	if s.mv != nil {
		s.mu.Unlock()
		return errMoving
	}
	s.mv = &Moving{To: to, Name: s.hostName(to), Start: s.o.Now().UTC().Truncate(time.Second), Step: "waiting for what is going on", All: len(st.Repos)}
	s.moveEnd = ""
	ctx := s.ctx
	s.mu.Unlock()
	fail := func(err error) error {
		s.mu.Lock()
		s.mv = nil
		s.mu.Unlock()
		return err
	}
	if to != "" {
		if err := s.o.Approve(to, true); err != nil {
			return fail(err)
		}
	}
	if _, err := s.hostOf(to); err != nil {
		if to != "" {
			_ = s.o.Approve(to, false)
		}
		return fail(hostError(err))
	}
	s.wg.Go(func() {
		without, err := s.move(ctx, to, fromCopies)
		end := "The repositories are on " + s.hostName(to) + " now."
		if len(without) > 0 {
			end += " Without a backup copy, so not there: " + strings.Join(without, ", ") + "."
		}
		if err != nil {
			end = "The repositories stay on " + s.hostName(st.Host) + ": " + err.Error()
			if to != "" {
				if aerr := s.o.Approve(to, false); aerr != nil {
					s.o.Logf("git server: taking back %s's approval: %v", s.hostName(to), aerr)
				}
			}
		}
		s.o.Logf("git server: %s", end)
		s.mu.Lock()
		s.mv, s.moveEnd = nil, end
		s.mu.Unlock()
		s.look(ctx)
		s.wake()
	})
	return nil
}

func (s *Service) step(done int, format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mv != nil {
		s.mv.Done, s.mv.Step = done, fmt.Sprintf(format, args...)
	}
}

// move does it. It returns the repositories that could not come, for want
// of a copy.
func (s *Service) move(ctx context.Context, to string, fromCopies bool) (without []string, err error) {
	// The copies first, so that no round of them meets the switch.
	s.copies.Lock()
	defer s.copies.Unlock()
	s.moving.Lock()
	defer s.moving.Unlock()
	st := s.State()
	dst, err := s.hostOf(to)
	if err != nil {
		return nil, err
	}
	var src Host
	if !fromCopies {
		if src, err = s.hostOf(st.Host); err != nil {
			return nil, err
		}
	}
	for i, r := range st.Repos {
		s.step(i, "copying %s", r.Name)
		if fromCopies {
			if err = s.putBack(ctx, dst, r, true); errors.Is(err, errNoCopy) {
				// The others need not stay down with it.
				without, err = append(without, r.Name), nil
			}
		} else {
			err = carry(ctx, src, dst, r)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.Name, err)
		}
	}
	s.step(len(st.Repos), "switching")
	if err := s.change(func(st *State) error { st.Host = to; return nil }); err != nil {
		return nil, err
	}
	// From here on the new machine has them; what is left on the old one
	// goes to its trash.
	if src != nil {
		for _, r := range st.Repos {
			if _, err := src.Do(ctx, gitrepo.Op{Kind: gitrepo.OpRemove, Spec: gitrepo.Spec{Name: r.Name}}, nil, nil); err != nil {
				s.o.Logf("git server: removing %s from %s: %v", r.Name, s.hostName(st.Host), err)
			}
		}
	}
	if st.Host != "" {
		if err := s.o.Approve(st.Host, false); err != nil {
			s.o.Logf("git server: taking back %s's approval: %v", s.hostName(st.Host), err)
		}
	}
	return without, nil
}

// carry copies r from src to dst and compares.
func carry(ctx context.Context, src, dst Host, r Repo) error {
	head := r.Head
	list, err := src.Do(ctx, gitrepo.Op{Kind: gitrepo.OpList}, nil, nil)
	if err != nil {
		return err
	}
	for _, i := range list.Repos {
		if i.Name == r.Name && i.Head != "" {
			head = i.Head
		}
	}
	pr, pw := io.Pipe()
	type sent struct {
		res gitrepo.Result
		err error
	}
	done := make(chan sent, 1)
	go func() {
		res, err := src.Do(ctx, gitrepo.Op{Kind: gitrepo.OpBundle, Spec: gitrepo.Spec{Name: r.Name}}, nil, pw)
		_ = pw.CloseWithError(err)
		done <- sent{res, err}
	}()
	got, err := dst.Do(ctx, gitrepo.Op{Kind: gitrepo.OpRestore, Replace: true, Spec: gitrepo.Spec{Name: r.Name, DefaultBranch: head}}, pr, nil)
	_ = pr.CloseWithError(errors.New("the other machine stopped"))
	from := <-done
	switch {
	case from.err != nil:
		return from.err
	case err != nil:
		return err
	case got.Digest != from.res.Digest:
		return apperr.New(apperr.Unavailable, "what arrived is not what was sent")
	}
	return nil
}
