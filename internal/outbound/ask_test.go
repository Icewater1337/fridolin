package outbound

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestAskOptions(t *testing.T) {
	t.Parallel()
	for q, want := range map[string][]string{
		"Should I merge PR #12 now?":                 {"Yes", "No"},
		"OK to rerun the flaky job?":                 {"Yes", "No"},
		"Should I merge now or wait for the review?": {"Merge now", "Wait for the review"},
		"Rebase onto main, or merge main in?":        {"Rebase onto main", "Merge main in"},
		"Do you want it done today or not?":          {"Yes", "No"},
		"Which colour should the button have?":       nil,
		"Should I keep red, green or blue?":          nil,
		"The tests are green.":                       nil,
		"Should I use A or B or C?":                  nil,
	} {
		if got := AskOptions(q); !slices.Equal(got, want) {
			t.Errorf("AskOptions(%q) = %q, want %q", q, got, want)
		}
	}
}

// The FrIDE #377 case: a long report with the question at its end comes
// to the owner as its question alone, the report as details.
func TestShortAskFromLongText(t *testing.T) {
	t.Parallel()
	report := "FrIDE inbox #7 · needs your reply\n" +
		"I finished the task. " + strings.Repeat("All checks ran and the diff is small. ", 12) + "\n\n" +
		"CI is green on PR #42.\n\n1. Should I merge PR #42 now?"
	got := ShortAsk("", nil, "", report)
	if got.Question != "Should I merge PR #42 now?" {
		t.Errorf("question = %q", got.Question)
	}
	if !slices.Equal(got.Options, []string{"Yes", "No"}) {
		t.Errorf("options = %q", got.Options)
	}
	if !strings.HasPrefix(got.Details, "I finished the task.") || strings.Contains(got.Details, "FrIDE inbox") {
		t.Errorf("details = %q", got.Details)
	}
}

func TestShortAskKeepsAShortQuestionWhole(t *testing.T) {
	t.Parallel()
	got := ShortAsk("", nil, "", "Rebase or merge main in?")
	if got.Question != "Rebase or merge main in?" || got.Details != "" || !slices.Equal(got.Options, []string{"Rebase", "Merge main in"}) {
		t.Errorf("got %+v", got)
	}
}

// FrIDE's own fields win over its long text, and its options over derived ones.
func TestShortAskTakesFridesFields(t *testing.T) {
	t.Parallel()
	got := ShortAsk("Ship it?", []string{" Ship ", "", "Hold"}, "the long report", "a long text nobody reads")
	if got.Question != "Ship it?" || got.Details != "the long report" || !slices.Equal(got.Options, []string{"Ship", "Hold"}) {
		t.Errorf("got %+v", got)
	}
}

// A question over the limit is cut, and what was cut is in the details.
func TestShortAskLimitsTheQuestion(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("word ", 80) + "ok?"
	got := ShortAsk(long, nil, "more", "")
	if n := utf8.RuneCountInString(got.Question); n > AskMaxRunes+2 {
		t.Errorf("question has %d runes", n)
	}
	if !strings.HasPrefix(got.Details, long) || !strings.HasSuffix(got.Details, "more") {
		t.Errorf("details = %q", got.Details)
	}
	if got.Options == nil {
		t.Error("options are nil, want an empty list")
	}
}
