package sched

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func historyRun(t *testing.T, at time.Time) Run {
	t.Helper()
	return Run{ID: NewRunID(at), Brain: "main", Agent: "brief", Kind: KindBrain, Trigger: TriggerSchedule, Started: at, Status: StatusOK}
}

// #963: a cut-short line at the end of runs.jsonl costs only itself.
func TestHistoryTornTail(t *testing.T) {
	s := NewStore(t.TempDir())
	now := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	first := historyRun(t, now)
	if err := s.Finish(first); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.agentDir("main", "brief"), "runs.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"id":"x","sta`)
	f.Close()
	next := historyRun(t, now.Add(time.Hour))
	if err := s.Finish(next); err != nil {
		t.Fatal(err)
	}
	runs, err := s.Runs("main", "brief", 0)
	if err != nil || len(runs) != 2 || runs[0].ID != next.ID || runs[1].ID != first.ID {
		t.Fatalf("runs %+v %v", runs, err)
	}
}

// #964: past maxHistoryRead the newest runs are read, and pruning keeps
// what lies before the window.
func TestHistoryNewestPastCap(t *testing.T) {
	s := NewStore(t.TempDir())
	dir := s.agentDir("main", "brief")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	var ids []string
	for i := 0; buf.Len() < maxHistoryRead+(4<<20); i++ {
		r := historyRun(t, now.Add(time.Duration(i)*time.Hour))
		r.Result = strings.Repeat("r", 100000)
		line, _ := json.Marshal(r)
		buf.Write(append(line, '\n'))
		ids = append(ids, r.ID)
	}
	path := filepath.Join(dir, "runs.jsonl")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	runs, err := s.Runs("main", "brief", 1)
	if err != nil || len(runs) != 1 || runs[0].ID != ids[len(ids)-1] {
		t.Fatalf("newest run: got %d runs, %v, want %s", len(runs), err, ids[len(ids)-1])
	}
	list, err := s.Listing()
	if err != nil {
		t.Fatal(err)
	}
	files := list[Key("main", "brief")]
	if len(files) == 0 || files[0].ID != ids[len(ids)-1] {
		t.Fatalf("listing starts with %v", files[:min(1, len(files))])
	}
	if err := s.Drop(files[:1]); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		if got, want := bytes.Contains(data, []byte(id)), i != len(ids)-1; got != want {
			t.Errorf("run %d (%s) kept %v, want %v", i, id, got, want)
		}
	}
}

// #965: an interrupted run's log counts with its size.
func TestInterruptedLogBytes(t *testing.T) {
	s := NewStore(t.TempDir())
	r := historyRun(t, time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC))
	if err := s.Begin(r); err != nil {
		t.Fatal(err)
	}
	log, err := s.OpenLog("main", "brief", r.ID, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	log.Line(strings.Repeat("x", 500<<10))
	log.Close()
	if _, err := s.Interrupted(r.Started.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	list, err := s.Listing()
	if err != nil {
		t.Fatal(err)
	}
	files := list[Key("main", "brief")]
	if len(files) != 1 || files[0].Bytes < 500<<10 {
		t.Fatalf("listing %s", fmt.Sprint(files))
	}
}
