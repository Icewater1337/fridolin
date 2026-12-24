package httpapi

import (
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// LoginURL is the address to open, with a login code in the fragment
// (which browsers never send to the server or put in logs). The code works
// once, within a minute (see dashsession.go), so the browser history keeps
// nothing that signs in.
func LoginURL(listen, code string) string {
	return "http://" + listen + "/#login=" + code
}

// SessionCookieName is the cookie that holds a dashboard session. Cookies
// belong to a host, not a port, so the port is in the name: a second bridge
// on this computer, in dev mode say, keeps its own.
func SessionCookieName(listen string) string {
	_, port, _ := net.SplitHostPort(listen)
	return "fridolin_session_" + port
}

// AllowedHosts returns the Host header values that may reach the server.
// listen has a port: validate refuses an http_listen that isLoopbackAddr
// cannot split.
func AllowedHosts(listen string) map[string]bool {
	_, port, _ := net.SplitHostPort(listen)
	return map[string]bool{
		listen:              true,
		"127.0.0.1:" + port: true,
		"localhost:" + port: true,
		"[::1]:" + port:     true,
	}
}

// HostGuard rejects requests whose Host is not this machine (DNS rebinding).
func HostGuard(allowed map[string]bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowed[strings.ToLower(r.Host)] {
			http.Error(w, "misdirected request", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// OriginGuard rejects state-changing requests that a browser sent on behalf
// of another site. Scripts (curl, Python, Node) send no Origin and pass.
func OriginGuard(allowed map[string]bool, next http.Handler) http.Handler {
	return originGuard(allowed, []string{"http://"}, next)
}

// originGuard is OriginGuard for origins of the given schemes: the
// tailnet listener also takes https://, since it serves the dashboard with
// TLS when the tailnet issues certificates.
func originGuard(allowed map[string]bool, schemes []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if o := strings.ToLower(r.Header.Get("Origin")); o != "" {
				var host string
				ok := false
				for _, scheme := range schemes {
					if host, ok = strings.CutPrefix(o, scheme); ok {
						break
					}
				}
				if !ok || !allowed[host] {
					http.Error(w, "cross-site request refused", http.StatusForbidden)
					return
				}
			}
			switch r.Header.Get("Sec-Fetch-Site") {
			case "", "same-origin", "none":
			default:
				http.Error(w, "cross-site request refused", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// RequireAuthorization refuses a request without an Authorization header
// before next sees it: on the tailnet /send and /ingest want the scripts
// token (or a run's), even where script_api.tokenless_send would let a
// caller on this machine in without one.
func RequireAuthorization(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(r.Header.Get("Authorization")) == "" {
			WriteErr(w, http.StatusUnauthorized, "a token is required on the tailnet: send Authorization: Bearer <scripts.token>")
			return
		}
		next(w, r)
	}
}

// APIGuard requires the dashboard token or a dashboard session on every API
// call, plus a custom header and a JSON body on writes (which a cross-site
// form cannot send).
func APIGuard(token *Token, requiresToken func() bool, signedIn func(*http.Request) bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// First, so the refusals below are not cached either.
		w.Header().Set("Cache-Control", "no-store")
		// compat: scripts that call the API send the token under this name;
		// the dashboard itself signs in with a session (see dashsession.go).
		if requiresToken() && !token.Matches(r.Header.Get("X-Bridge-Token")) && !signedIn(r) {
			WriteErr(w, http.StatusUnauthorized, "missing or wrong dashboard token")
			return
		}
		if CheckWrite(w, r) {
			next.ServeHTTP(w, r)
		}
	})
}

// CheckWrite holds a write to what APIGuard asks of one, the dashboard
// header and a JSON body of at most 1 MiB (an upload to the Files page:
// multipart, of at most MaxUploadBody; the app's voice message: audio,
// of at most maxVoiceBytes; its attachments: multipart, of at most
// MaxUploadBody), and answers it when it falls
// short. It reports whether the request may go on. An upload's body may
// take longer than the server's ReadTimeout while it keeps arriving
// (uploadBody).
func CheckWrite(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	if r.Header.Get("X-Bridge-Dashboard") != "1" {
		WriteErr(w, http.StatusForbidden, "missing X-Bridge-Dashboard header")
		return false
	}
	if r.Method == http.MethodPost && r.URL.Path == UploadPath && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, uploadBody(w, r.Body, uploadIdle), MaxUploadBody)
		return true
	}
	if r.Method == http.MethodPost && r.URL.Path == AttachPath && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, uploadBody(w, r.Body, uploadIdle), MaxUploadBody)
		return true
	}
	if r.Method == http.MethodPost && r.URL.Path == VoicePath && strings.HasPrefix(r.Header.Get("Content-Type"), "audio/") {
		r.Body = http.MaxBytesReader(w, uploadBody(w, r.Body, uploadIdle), maxVoiceBytes)
		return true
	}
	if r.ContentLength != 0 && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		WriteErr(w, http.StatusUnsupportedMediaType, "send JSON")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	return true
}

// uploadIdle is how long an upload may send nothing before it is cut off.
const uploadIdle = 60 * time.Second

// uploadBody lifts the server's 30-second ReadTimeout off an upload's body,
// which on a slow phone connection takes minutes: each read pushes the
// connection's read deadline to idle from now, so the upload lasts as long
// as bytes keep arriving and a stalled one is still cut off. Its size limit
// stays the caller's, and only signed-in requests get here.
func uploadBody(w http.ResponseWriter, body io.ReadCloser, idle time.Duration) io.ReadCloser {
	return &progressBody{ReadCloser: body, rc: http.NewResponseController(w), idle: idle}
}

type progressBody struct {
	io.ReadCloser
	rc   *http.ResponseController
	idle time.Duration
}

func (b *progressBody) Read(p []byte) (int, error) {
	// A writer without deadlines (a test's recorder) keeps the server's.
	_ = b.rc.SetReadDeadline(time.Now().Add(b.idle))
	return b.ReadCloser.Read(p)
}

// dashboardCSP is the page's Content-Security-Policy. Its scripts and
// styles come from the bridge alone, never inline. Trusted Types with no
// policy at all keep it that way for HTML: the page builds every element
// with lib/dom.js and never parses a string into the DOM, so a string
// that reaches innerHTML, document.write or the like is refused, not
// run. No plugin content either.
const dashboardCSP = "default-src 'self'; img-src 'self' data: blob:; style-src 'self'; script-src 'self'; connect-src 'self'; " +
	"frame-src http://127.0.0.1:* http://localhost:*; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; " +
	"object-src 'none'; require-trusted-types-for 'script'; trusted-types 'none'"

func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", dashboardCSP)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		// The app records voice messages (docs/APP.md); nothing else may
		// use the microphone.
		if strings.HasPrefix(r.URL.Path, "/app/") {
			h.Set("Permissions-Policy", "camera=(), microphone=(self), geolocation=()")
		} else {
			h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		}
		// A site that opened the dashboard in a window gets no handle on
		// it, and no other site may load its files.
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}
