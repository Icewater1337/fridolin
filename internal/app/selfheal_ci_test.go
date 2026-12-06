package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/ghapp/ghapptest"
)

// TestSelfHealCI: a red pull-request run is rerun up to max_attempts times,
// then one issue is filed, once, and only in the repositories of
// selfheal.repos; mode log records without acting.
func TestSelfHealCI(t *testing.T) {
	t.Parallel()
	tb, _ := serveTestBridge(t, `, "selfheal": {"repos": ["fridolin"], "max_attempts": 2}`)
	fake := useFakeGitHub(t, tb.github)
	creds, err := tb.github.client.Convert(context.Background(), ghapptest.Code)
	if err != nil {
		t.Fatal(err)
	}
	if err := tb.github.secrets.save(creds); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	runs := func(name string, attempt int) {
		fake.RunsJSON = fmt.Sprintf(`[{"id":9,"name":%q,"head_branch":"feat/x","head_repository":{"full_name":"you/fridolin"},"head_sha":"abcdef1234567890","html_url":"https://example.com/run/9","run_attempt":%d,"status":"completed","conclusion":"failure","updated_at":%q}]`,
			name, attempt, now.Add(-time.Minute).Format(time.RFC3339))
	}
	records := func() string {
		recs, _ := tb.selfhealStore().All()
		var got []string
		for _, r := range recs {
			got = append(got, r.Action+":"+r.Outcome)
		}
		return strings.Join(got, " ")
	}

	runs("go", 1)
	tb.agents.ciRepair(now)
	if got := fmt.Sprint(fake.Reruns); got != "[you/fridolin#9]" {
		t.Fatalf("reruns: %s", got)
	}
	runs("go", 3) // two reruns did not help
	tb.agents.ciRepair(now)
	tb.agents.ciRepair(now)
	if len(fake.Issues) != 1 || !strings.HasPrefix(fake.Issues[0], "you/fridolin: CI red: run 9") {
		t.Fatalf("issues: %v", fake.Issues)
	}
	if len(fake.Reruns) != 1 {
		t.Errorf("reran past the limit: %v", fake.Reruns)
	}
	if got := records(); !strings.Contains(got, "rerun_ci:ok") || !strings.Contains(got, "file_issue:ok") {
		t.Errorf("log: %s", got)
	}
	// A fork's run is left alone, however red.
	fork := len(fake.Reruns)
	runs("go", 1)
	fake.RunsJSON = strings.Replace(strings.Replace(fake.RunsJSON, `"id":9`, `"id":11`, 1), `"full_name":"you/fridolin"`, `"full_name":"stranger/fridolin"`, 1)
	tb.agents.ciRepair(now)
	if len(fake.Reruns) != fork {
		t.Errorf("reran a fork's run: %v", fake.Reruns)
	}
	// A critical workflow is not repaired.
	fake.RunsJSON = strings.Replace(fake.RunsJSON, `"id":9`, `"id":10`, 1)
	runs("secret scan", 1)
	fake.RunsJSON = strings.Replace(fake.RunsJSON, `"id":9`, `"id":10`, 1)
	tb.agents.ciRepair(now)
	if len(fake.Reruns) != 1 || !strings.Contains(records(), "escalate:ok") {
		t.Errorf("critical run: reruns %v, log %s", fake.Reruns, records())
	}
}
