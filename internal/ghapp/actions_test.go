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
