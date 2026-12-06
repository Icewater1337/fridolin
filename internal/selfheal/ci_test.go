package selfheal

import (
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/ghapp"
)

func TestCI(t *testing.T) {
	now := time.Now()
	red := ghapp.WorkflowRun{ID: 1, Name: "go", Branch: "b", Status: "completed", Conclusion: "failure", Attempt: 1, Updated: now.Add(-time.Hour)}
	red.HeadRepository.FullName = "you/fridolin"
	for _, tc := range []struct {
		name string
		mod  func(*ghapp.WorkflowRun)
		h    []Record
		want CIStep
	}{
		{"first red: rerun", func(*ghapp.WorkflowRun) {}, nil, CIRerun},
		{"rerun bound", func(r *ghapp.WorkflowRun) { r.Attempt = 4 }, nil, CIFileIssue},
		{"issue filed once", func(r *ghapp.WorkflowRun) { r.Attempt = 4 }, []Record{{Action: "file_issue", Outcome: OutcomeOK}}, CISkip},
		{"failed issue is retried", func(r *ghapp.WorkflowRun) { r.Attempt = 4 }, []Record{{Action: "file_issue", Outcome: OutcomeFailed}}, CIFileIssue},
		{"fork", func(r *ghapp.WorkflowRun) { r.HeadRepository.FullName = "stranger/fridolin" }, nil, CISkip},
		{"running", func(r *ghapp.WorkflowRun) { r.Status = "in_progress" }, nil, CISkip},
		{"green", func(r *ghapp.WorkflowRun) { r.Conclusion = "success" }, nil, CISkip},
		{"stale", func(r *ghapp.WorkflowRun) { r.Updated = now.Add(-48 * time.Hour) }, nil, CISkip},
		{"critical", func(r *ghapp.WorkflowRun) { r.Name = "secret scan" }, nil, CIEscalate},
	} {
		r := red
		tc.mod(&r)
		if got, why := CIDecide(cfg(), "you/fridolin", r, tc.h, now); got != tc.want {
			t.Errorf("%s: %v (%s), want %v", tc.name, got, why, tc.want)
		}
	}
	runs := []ghapp.WorkflowRun{{ID: 4, Name: "go", Branch: "b"}, {ID: 3, Name: "go", Branch: "b"}, {ID: 2, Name: "go", Branch: "b"}, {ID: 1, Name: "web", Branch: "b"}}
	for i := range runs {
		runs[i].HeadRepository.FullName = "you/fridolin"
	}
	runs[0].HeadRepository.FullName = "stranger/fridolin" // a fork's run is not the newest
	if got := CINewest("you/fridolin", runs); len(got) != 2 || got[0].ID != 3 || got[1].ID != 1 {
		t.Errorf("newest: %+v", got)
	}
}
