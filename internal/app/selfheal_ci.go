package app

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/ghapp"
	"github.com/Icewater1337/fridolin/internal/selfheal"
	"github.com/Icewater1337/fridolin/internal/textx"
)

// ciRepair is the self-heal step for red CI (docs/SELFHEAL.md), run by the
// doctor: in each selfheal.repos repository of the GitHub app's owner it
// reruns the failed jobs of a pull request's newest red run, up to
// max_attempts times, and files one issue when it stays red, for the
// fix-bugs agent. It touches no other repository and nothing else in
// them, and in mode "log" it only records what it would do.
func (a *agents) ciRepair(now time.Time) {
	cfg := a.b.cfgs.Get().SelfHeal
	g := a.b.github
	if g == nil || (cfg.Mode != "on" && cfg.Mode != "log") {
		return
	}
	creds, ok, err := g.secrets.load()
	if err != nil || !ok {
		return // no GitHub app: nothing to repair with
	}
	store := a.b.selfhealStore()
	grant := func(repo string) chat.GitHubGrant {
		return chat.GitHubGrant{Repos: []string{repo}, Permissions: map[string]string{"actions": "write", "issues": "write", "metadata": "read"}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for _, name := range cfg.Repos {
		repo := creds.Owner + "/" + name
		tok, revoke, err := g.Mint(ctx, grant(repo))
		if err != nil {
			log.Printf("self-heal: CI of %s: %v", repo, err)
			continue
		}
		runs, err := g.client.Runs(ctx, tok, repo)
		if err != nil {
			log.Printf("self-heal: CI of %s: %v", repo, err)
			revoke()
			continue
		}
		for _, run := range selfheal.CINewest(repo, runs) {
			a.ciRun(ctx, cfg.Mode, store, g.client, tok, repo, run, cfg, now)
		}
		revoke()
	}
}

func (a *agents) ciRun(ctx context.Context, mode string, store *selfheal.Store, c *ghapp.Client, tok, repo string, run ghapp.WorkflowRun, cfg config.SelfHealConfig, now time.Time) {
	key := selfheal.CIKey(repo, run.ID)
	hist, _ := store.History(key)
	step, why := selfheal.CIDecide(cfg, repo, run, hist, now)
	if step == selfheal.CISkip {
		return
	}
	rec := func(action, outcome, detail string) {
		_ = store.Add(selfheal.Record{Time: now, Key: key, Source: selfheal.SourceCI, Action: action, Outcome: outcome, Detail: detail})
	}
	if len(hist) == 0 {
		rec("failure", selfheal.OutcomeFailed, fmt.Sprintf("%s on %s: %s", run.Name, run.Branch, run.URL))
	}
	var action string
	switch step {
	case selfheal.CIRerun:
		action = "rerun_ci"
	case selfheal.CIFileIssue:
		action = "file_issue"
	case selfheal.CIEscalate:
		rec("escalate", selfheal.OutcomeOK, why+" (no repair: the owner decides)")
		return
	case selfheal.CISkip:
		return
	}
	if mode == "log" {
		rec(action, selfheal.OutcomeDryRun, why)
		return
	}
	var err error
	detail := why
	if step == selfheal.CIRerun {
		err = c.RerunFailed(ctx, tok, repo, run.ID)
	} else {
		// Nothing from the run but numbers and GitHub's own link: a branch or
		// workflow name is free text that someone else chose.
		title := fmt.Sprintf("CI red: run %d", run.ID)
		body := fmt.Sprintf("A pull request's CI run (commit %s) is red after %d runs: %s\n\nFiled by Fridolin's self-heal watcher, which reruns a red run up to %d times first.", textx.Truncate(run.SHA, 12), run.Attempt, run.URL, cfg.MaxAttempts)
		var is ghapp.Issue
		if is, err = c.CreateIssue(ctx, tok, repo, title, body); err == nil {
			detail = is.URL
		}
	}
	if err != nil {
		rec(action, selfheal.OutcomeFailed, err.Error())
		return
	}
	rec(action, selfheal.OutcomeOK, detail)
}
