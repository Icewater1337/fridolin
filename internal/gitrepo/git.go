package gitrepo

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/Icewater1337/fridolin/internal/platform"
)

// maxPush is the most a push may send.
const maxPush = "2g"

// config is git's configuration for every command the engine runs; the
// machine's and the user's own configurations do not count (command).
func (e *Engine) config() []string {
	c := []string{
		// The core and a node may run as another user than the folder's.
		"safe.directory=*",
		"core.hooksPath=" + e.hooksDir(),
		"gc.auto=0", "maintenance.auto=false", "receive.autogc=false",
		"receive.maxInputSize=" + maxPush,
		// A push of malformed objects (paths like .git, a crafted
		// .gitmodules) would go on to every clone. Fetches stay unchecked:
		// an original with old fsck warnings must still come in.
		"receive.fsckObjects=true",
		// What a branch held when tells a fast-forward from a copy of the
		// default branch (merged).
		"core.logAllRefUpdates=always",
		"core.quotePath=false",
		"transfer.hideRefs=refs/seen", "transfer.hideRefs=refs/agreed", "transfer.hideRefs=refs/gone",
		"uploadpack.allowFilter=true",
		// To the original over https alone, following it nowhere else: the
		// token would go along.
		"protocol.allow=never", "protocol.https.allow=always", "http.followRedirects=false",
		"credential.helper=",
		// A connection that went silent ends: until it does, the
		// repository is held.
		"http.lowSpeedLimit=1", "http.lowSpeedTime=120",
	}
	if e.fileUpstreams {
		c = append(c, "protocol.file.allow=always")
	}
	return c
}

// command is git with args in dir, in an environment without the caller's
// git settings, with env added.
func (e *Engine) command(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	var full []string
	for _, c := range e.config() {
		full = append(full, "-c", c)
	}
	cmd := exec.CommandContext(ctx, e.git, append(full, args...)...) // #nosec G204 -- git, with arguments the engine makes
	cmd.Dir = dir
	for _, kv := range cmd.Environ() {
		if name, _, _ := strings.Cut(kv, "="); !strings.HasPrefix(name, "GIT_") && name != "LC_ALL" && name != "LANGUAGE" && name != "HOME" && name != "XDG_CONFIG_HOME" {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	// A HOME without a .netrc, from which curl would take a sign-in.
	cmd.Env = append(cmd.Env, "HOME="+e.root, "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0",
		"GIT_COMMITTER_NAME=Fridolin", "GIT_COMMITTER_EMAIL=fridolin@localhost")
	cmd.Env = append(cmd.Env, env...)
	platform.IsolateProcessGroup(cmd)
	return cmd
}

// gitError is a git command that failed, with what it said.
type gitError struct {
	what   string
	stdout string
	stderr string
	err    error
}

func (g *gitError) Error() string {
	msg := strings.TrimSpace(g.stderr)
	if msg == "" {
		msg = g.err.Error()
	}
	if len(msg) > 2000 {
		msg = msg[:2000] + "…"
	}
	return "git " + g.what + ": " + msg
}

func (g *gitError) Unwrap() error { return g.err }

// run runs git and returns what it wrote.
func (e *Engine) run(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	return e.runIn(ctx, dir, env, "", args...)
}

// runIn is run with stdin.
func (e *Engine) runIn(ctx context.Context, dir string, env []string, stdin string, args ...string) (string, error) {
	cmd := e.command(ctx, dir, env, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		return stdout.String(), &gitError{what: args[0], stdout: stdout.String(), stderr: stderr.String(), err: err}
	}
	return stdout.String(), nil
}

// exited reports whether err is git ending with code.
func exited(err error, code int) bool {
	ee, ok := errors.AsType[*exec.ExitError](err)
	return ok && ee.ExitCode() == code
}

// upstreamEnv signs git in to u, in the environment: never an argument,
// which every process list shows.
func upstreamEnv(u *Upstream) []string {
	if u.Token == "" {
		return nil
	}
	user := u.User
	if user == "" {
		user = "oauth2"
	}
	return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http." + u.URL + ".extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+u.Token))}
}

// clean is s without u's token, should git or the original ever say it.
func (u *Upstream) clean(s string) string {
	if u.Token == "" {
		return s
	}
	return strings.NewReplacer(u.Token, "…", strings.Fields(upstreamEnv(u)[2])[2], "…").Replace(s)
}

// unreachable are the words of git and curl for an original that does not
// answer. What is not among them is an answer, such as a refusal: taking
// one for silence would keep a push that must not be.
var unreachable = []string{
	"could not resolve host", "couldn't resolve host", "failed to connect", "couldn't connect", "connection refused", "connection timed out",
	"operation timed out", "operation too slow", "connection reset", "network is unreachable", "no route to host", "recv failure", "send failure", "empty reply from server",
	"returned error: 408", "returned error: 429", "ssl_error_syscall", "ssl connection timeout", "gnutls recv error", "the remote end hung up unexpectedly", "unexpected disconnect",
	"requested url returned error: 500", "requested url returned error: 502", "requested url returned error: 503", "requested url returned error: 504",
	"does not appear to be a git repository", // a folder that is away, in the tests
}

// refusedRe is a 4xx status that means no: not a timeout (408) or too many
// requests (429), after which the same push may go.
var refusedRe = regexp.MustCompile(`returned error: 4(0[0-79]|1[0-9]|2[0-8]|[3-9][0-9])`)

// upstreamError is what a git command that talked to the original failed
// with: CodeUnreachable when the original did not answer.
func (u *Upstream) upstreamError(ctx context.Context, err error) *Error {
	text := err.Error()
	if ge, ok := errors.AsType[*gitError](err); ok {
		text = ge.stderr
	}
	low := strings.ToLower(text)
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errf(CodeUnreachable, "the original did not answer in time")
	}
	// An answer, whatever git says of the connection after it.
	refusal := refusedRe.MatchString(low)
	for _, w := range unreachable {
		if !refusal && strings.Contains(low, w) {
			return errf(CodeUnreachable, "the original does not answer: %s", oneLine(u.clean(text)))
		}
	}
	switch {
	case strings.Contains(low, "returned error: 401"), strings.Contains(low, "authentication failed"), strings.Contains(low, "could not read username"):
		return errf(CodeFailed, "the original does not accept Fridolin's sign-in")
	case strings.Contains(low, "returned error: 403"):
		return errf(CodeFailed, "the original does not let Fridolin do this (403)")
	case strings.Contains(low, "returned error: 404"), strings.Contains(low, "repository not found"):
		return errf(CodeFailed, "the original is not there, or Fridolin may not see it (404)")
	case strings.Contains(low, "returned error: 301"), strings.Contains(low, "returned error: 302"), strings.Contains(low, "returned error: 307"), strings.Contains(low, "returned error: 308"):
		return errf(CodeFailed, "the original has moved to another address: link it again")
	}
	return errf(CodeFailed, "%s", oneLine(u.clean(text)))
}

// oneLine is git's stderr as one line, with what the other side said
// first.
func oneLine(s string) string {
	said, own := []string{}, []string{}
	for line := range strings.Lines(s) {
		line = strings.TrimSpace(line)
		if r, ok := strings.CutPrefix(line, "remote:"); ok {
			if r = strings.TrimSpace(r); r != "" {
				said = append(said, r)
			}
		} else if line != "" {
			own = append(own, line)
		}
	}
	if len(said) > 0 {
		own = said
	}
	out := strings.Join(own, "; ")
	if len(out) > 600 {
		out = out[:600] + "…"
	}
	return out
}

// tail keeps the last part of what a git serving a client says.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if over := len(t.b) - 4096; over > 0 {
		t.b = append(t.b[:0], t.b[over:]...)
	}
	return len(p), nil
}

// watched remembers how reading r failed, to tell it from a git that wants
// no more.
type watched struct {
	r   io.Reader
	err error
}

func (w *watched) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		w.err = err
	}
	return n, err
}

// serve runs one of git's services in dir between in and out.
func (e *Engine) serve(ctx context.Context, dir string, env []string, in io.Reader, out io.Writer, args ...string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := e.command(ctx, dir, env, args...)
	var stderr tail
	cmd.Stdout, cmd.Stderr = out, &stderr
	// A pipe of its own: with in as Stdin, Wait waits for in to end, which
	// a client that sent everything git wants may put off.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		// An in that breaks off is no end: git must not take what came of
		// it for all.
		src := &watched{r: in}
		if _, err := io.Copy(stdin, src); err != nil && src.err != nil {
			cancel(fmt.Errorf("what the client sends broke off: %w", src.err))
			return
		}
		_ = stdin.Close()
	}()
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return fmt.Errorf("git %s: %w: %s", args[0], err, oneLine(string(stderr.b)))
	}
	return nil
}
