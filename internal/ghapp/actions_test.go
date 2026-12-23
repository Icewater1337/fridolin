package ghapp_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Icewater1337/fridolin/internal/ghapp"
)

// Runs, RerunFailed and CreateIssue call the paths GitHub documents.
func TestRunsRerunIssue(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.RequestURI())
		switch r.Method + " " + r.URL.Path {
		case "GET /repos/you/fridolin/actions/runs":
			_, _ = w.Write([]byte(`{"workflow_runs":[{"id":9,"name":"go","head_branch":"b","run_attempt":2,"status":"completed","conclusion":"failure"}]}`))
		case "POST /repos/you/fridolin/actions/runs/9/rerun-failed-jobs":
			w.WriteHeader(http.StatusCreated)
		case "POST /repos/you/fridolin/issues":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"number":5,"title":"t","html_url":"https://example.com/5"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c, ctx := &ghapp.Client{API: srv.URL}, context.Background()
	runs, err := c.Runs(ctx, "tok", "you/fridolin")
	if err != nil || len(runs) != 1 || runs[0].ID != 9 || runs[0].Attempt != 2 {
		t.Fatalf("runs: %+v, %v", runs, err)
	}
	if err := c.RerunFailed(ctx, "tok", "you/fridolin", 9); err != nil {
		t.Fatal(err)
	}
	if is, err := c.CreateIssue(ctx, "tok", "you/fridolin", "t", "b"); err != nil || is.Number != 5 {
		t.Fatalf("issue: %+v, %v", is, err)
	}
	if err := c.RerunFailed(ctx, "tok", "not a repo", 9); err == nil {
		t.Error("a bad repo name was sent to GitHub")
	}
	if len(calls) != 3 {
		t.Errorf("calls: %v", calls)
	}
}

// PullsFrom asks for a branch's pull requests of every state, the head
// named with the repository's owner, and reads merged_at.
func TestPullsFrom(t *testing.T) {
	t.Parallel()
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Method + " " + r.URL.Path + " head=" + r.URL.Query().Get("head") + " state=" + r.URL.Query().Get("state")
		_, _ = w.Write([]byte(`[{"number":4,"state":"closed","merged_at":"2026-12-01T10:00:00Z","html_url":"https://example.com/4"},{"number":3,"state":"closed","merged_at":null}]`))
	}))
	defer srv.Close()
	c := &ghapp.Client{API: srv.URL}
	prs, err := c.PullsFrom(context.Background(), "tok", "you/fridolin", "feat/a b")
	if err != nil || len(prs) != 2 || prs[0].MergedAt == nil || prs[1].MergedAt != nil || prs[0].Number != 4 {
		t.Fatalf("pulls: %+v, %v", prs, err)
	}
	if want := "GET /repos/you/fridolin/pulls head=you:feat/a b state=all"; got != want {
		t.Errorf("asked %q, want %q", got, want)
	}
	if _, err := c.PullsFrom(context.Background(), "tok", "you/fridolin", ""); err == nil {
		t.Error("no branch was sent to GitHub")
	}
}
