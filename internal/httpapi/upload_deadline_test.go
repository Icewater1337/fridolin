package httpapi

import (
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// serveUploads serves h with NewServer's timeouts, ReadTimeout shortened
// to readTimeout, and returns its base URL.
func serveUploads(t *testing.T, readTimeout time.Duration, h http.HandlerFunc) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(h)
	srv.ReadTimeout = readTimeout
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "http://" + ln.Addr().String()
}

// postSlowly sends chunks of body, one every gap, then stops; stall keeps
// the request open afterwards instead of finishing it.
func postSlowly(url, ctype string, chunks []string, gap time.Duration, stall bool) (*http.Response, error) {
	pr, pw := io.Pipe()
	go func() {
		for _, c := range chunks {
			if _, err := pw.Write([]byte(c)); err != nil {
				return
			}
			time.Sleep(gap)
		}
		if !stall {
			_ = pw.Close()
		}
	}()
	req, _ := http.NewRequest("POST", url, pr)
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("X-Bridge-Dashboard", "1")
	return http.DefaultClient.Do(req)
}

// An app attachment that takes far longer than ReadTimeout still arrives
// while its bytes keep coming.
func TestSlowUploadOutlastsReadTimeout(t *testing.T) {
	t.Parallel()
	url := serveUploads(t, 200*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
		if !CheckWrite(w, r) {
			return
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			WriteErr(w, http.StatusBadRequest, err.Error())
			return
		}
		_, _ = w.Write(b)
	})
	chunks := strings.Split("--b\r\n|Content-Disposition: form-data; name=\"file\"; filename=\"a.m4a\"\r\n\r\n|ab|cd|ef|gh|ij|kl|\r\n--b--\r\n", "|")
	start := time.Now()
	resp, err := postSlowly(url+AttachPath, "multipart/form-data; boundary=b", chunks, 100*time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(got) != strings.Join(chunks, "") {
		t.Fatalf("status=%d body=%q", resp.StatusCode, got)
	}
	if d := time.Since(start); d < 4*200*time.Millisecond {
		t.Fatalf("the upload took %v, not longer than the read timeout: the test proves nothing", d)
	}
}

// An upload that stops sending is cut off once it has been idle that long,
// long before the read timeout (which the upload lifted) would.
func TestStalledUploadIsCutOff(t *testing.T) {
	t.Parallel()
	readErr := make(chan error, 1)
	url := serveUploads(t, time.Minute, func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, uploadBody(w, r.Body, 200*time.Millisecond))
		readErr <- err
	})
	go func() {
		resp, err := postSlowly(url+AttachPath, "multipart/form-data; boundary=b", []string{"--b\r\n"}, 0, true)
		if err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case err := <-readErr:
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatalf("read error %v, want a timeout", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a stalled upload was not cut off")
	}
}
