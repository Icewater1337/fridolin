package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// The fride_threads table: coding work the core brain handed to FrIDE on a
// node (docs/NODES.md, "FrIDE"). A row ties fridolin's thread number, which
// the chat and the core brain's tools use, to the chat that started it and
// to where the work is now: the node, the FrIDE instance on it ('' for
// the node's own FrIDE), FrIDE's own thread there and the task it went
// to. A move changes the node and the task; the number stays. A thread on
// an instance stays on it.

// migrateV6 adds fride_threads (after M5's policy tables, migrateV5).
func migrateV6(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE fride_threads (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			chat_jid     TEXT NOT NULL,             -- where its news goes
			brain        TEXT NOT NULL DEFAULT '',  -- whose history records it
			message      TEXT NOT NULL,             -- what was handed over
			repos        TEXT NOT NULL DEFAULT '[]',
			want_node    TEXT NOT NULL DEFAULT '',  -- a node id, name or tag it must run on
			node         TEXT NOT NULL DEFAULT '',  -- '' while it waits for one
			fride_thread INTEGER NOT NULL DEFAULT 0, -- FrIDE's thread on node, 0 for none
			task_id      TEXT NOT NULL DEFAULT '',
			branch       TEXT NOT NULL DEFAULT '',
			state        TEXT NOT NULL DEFAULT 'queued', -- queued, sent, closed
			fride_status TEXT NOT NULL DEFAULT '',  -- the thread's status as FrIDE last said
			archive      TEXT NOT NULL DEFAULT '',  -- the closed workspace's archive in the vault
			rationale    TEXT NOT NULL DEFAULT '',  -- the rationale document FrIDE wrote at the close
			created_at   DATETIME NOT NULL,
			updated_at   DATETIME NOT NULL
		)`,
		`CREATE INDEX fride_threads_by_node ON fride_threads (node, fride_thread)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return err
		}
	}
	return nil
}

// The states of a fride thread.
const (
	FrideQueued = "queued"
	FrideSent   = "sent"
	FrideClosed = "closed"
)

// FrideThread is one row of fride_threads.
type FrideThread struct {
	ID       int64
	Chat     string
	Brain    string
	Message  string
	Repos    []string
	WantNode string
	Node     string
	// Instance is the FrIDE instance the work is for and stays on (docs/
	// NODES.md, "The core and FrIDE instances"); "" is a node's own FrIDE.
	Instance    string
	FrideThread int
	TaskID      string
	Branch      string
	State       string
	FrideStatus string
	Archive     string
	Rationale   string
	// Failovers counts the times the work left a node that could not
	// serve it; each placement after one sends FrIDE a ref of its own.
	Failovers int
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ErrNoFrideThread is a thread number fride_threads does not have.
var ErrNoFrideThread = errors.New("no such FrIDE thread")

const frideColumns = `id, chat_jid, brain, message, repos, want_node, node, instance, fride_thread, task_id, branch, state, fride_status, archive, rationale, failovers, created_at, updated_at`

func scanFride(row interface{ Scan(...any) error }) (FrideThread, error) {
	var t FrideThread
	var repos string
	err := row.Scan(&t.ID, &t.Chat, &t.Brain, &t.Message, &repos, &t.WantNode, &t.Node, &t.Instance, &t.FrideThread, &t.TaskID, &t.Branch, &t.State, &t.FrideStatus, &t.Archive, &t.Rationale, &t.Failovers, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNoFrideThread
	}
	if err == nil {
		_ = json.Unmarshal([]byte(repos), &t.Repos)
	}
	return t, err
}

// AddFrideThread records a new thread, queued, and returns its number.
func (s *Store) AddFrideThread(ctx context.Context, t FrideThread) (int64, error) {
	repos, err := json.Marshal(nonNil(t.Repos))
	if err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `INSERT INTO fride_threads (chat_jid, brain, message, repos, want_node, instance, state, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.Chat, t.Brain, t.Message, string(repos), t.WantNode, t.Instance, FrideQueued, now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// SaveFrideThread writes where t is now: node, FrIDE's thread, task,
// branch, state, status and archive. The instance stays what
// AddFrideThread recorded.
func (s *Store) SaveFrideThread(ctx context.Context, t FrideThread) error {
	res, err := s.db.ExecContext(ctx, `UPDATE fride_threads SET node = ?, fride_thread = ?, task_id = ?, branch = ?, state = ?, fride_status = ?, archive = ?, rationale = ?, failovers = ?, updated_at = ? WHERE id = ?`,
		t.Node, t.FrideThread, t.TaskID, t.Branch, t.State, t.FrideStatus, t.Archive, t.Rationale, t.Failovers, time.Now().UTC(), t.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoFrideThread
	}
	return nil
}

// SetFrideThreadInstance makes thread id work for instance ("" for a
// node's own FrIDE) in repos: instance work that a node's own FrIDE takes
// instead.
func (s *Store) SetFrideThreadInstance(ctx context.Context, id int64, instance string, repos []string) error {
	data, err := json.Marshal(nonNil(repos))
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE fride_threads SET instance = ?, repos = ?, updated_at = ? WHERE id = ?`, instance, string(data), time.Now().UTC(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoFrideThread
	}
	return nil
}

// SetFrideThreadChat makes chat where thread id's news goes.
func (s *Store) SetFrideThreadChat(ctx context.Context, id int64, chat string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE fride_threads SET chat_jid = ?, updated_at = ? WHERE id = ?`, chat, time.Now().UTC(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoFrideThread
	}
	return nil
}

// GetFrideThread reads thread id.
func (s *Store) GetFrideThread(ctx context.Context, id int64) (FrideThread, error) {
	return scanFride(s.db.QueryRowContext(ctx, `SELECT `+frideColumns+` FROM fride_threads WHERE id = ?`, id))
}

// FrideThreadOn finds the thread whose work is FrIDE's thread on node, in
// its FrIDE instance ("" for the node's own FrIDE).
func (s *Store) FrideThreadOn(ctx context.Context, node, instance string, frideThread int) (FrideThread, error) {
	return scanFride(s.db.QueryRowContext(ctx, `SELECT `+frideColumns+` FROM fride_threads WHERE node = ? AND instance = ? AND fride_thread = ? ORDER BY id DESC LIMIT 1`, node, instance, frideThread))
}

// FrideThreads lists the threads in state ("" for all), oldest first.
func (s *Store) FrideThreads(ctx context.Context, state string) ([]FrideThread, error) {
	q, args := `SELECT `+frideColumns+` FROM fride_threads ORDER BY id`, []any{}
	if state != "" {
		q, args = `SELECT `+frideColumns+` FROM fride_threads WHERE state = ? ORDER BY id`, []any{state}
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FrideThread
	for rows.Next() {
		t, err := scanFride(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// migrateV8 adds the FrIDE instance a thread is on: ” for a node's own
// FrIDE, which every thread before it was.
func migrateV8(tx *sql.Tx) error {
	stmts := []string{
		`ALTER TABLE fride_threads ADD COLUMN instance TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX fride_threads_by_instance ON fride_threads (node, instance, fride_thread)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return err
		}
	}
	return nil
}

// The fride_news table keeps what FrIDE said about each thread in full:
// the chat gets a few lines of it, the dashboard all of it.

// migrateV7 adds fride_news.
func migrateV7(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE fride_news (
			id        INTEGER PRIMARY KEY AUTOINCREMENT,
			thread    INTEGER NOT NULL,             -- fride_threads.id
			kind      TEXT NOT NULL,                -- started, update, question, done, failed
			text      TEXT NOT NULL,                -- FrIDE's text, whole
			at        DATETIME NOT NULL
		)`,
		`CREATE INDEX fride_news_by_thread ON fride_news (thread, id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return err
		}
	}
	return nil
}

// migrateV18 keeps a question's short form beside FrIDE's text: the
// question, the answers to tap (a JSON array) and the details.
func migrateV18(tx *sql.Tx) error {
	for _, q := range []string{
		`ALTER TABLE fride_news ADD COLUMN question TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE fride_news ADD COLUMN options TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE fride_news ADD COLUMN details TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

// MaxFrideNews is how many pieces of news a thread keeps.
const MaxFrideNews = 50

// FrideAnswer is the kind of a fride_news row that is no news of FrIDE's
// but the owner's answer, given in the app, to the question before it. The
// other kinds are nodeproto's.
const FrideAnswer = "answer"

// FrideNewsItem is one row of fride_news.
type FrideNewsItem struct {
	ID     int64
	Thread int64
	Kind   string
	Text   string
	At     time.Time
	// Question, Options and Details are a question's short form as FrIDE
	// sent it; empty for news from a FrIDE that sends Text alone.
	Question string
	Options  []string
	Details  string
}

// AddFrideNews records news of thread, and keeps the thread's latest
// MaxFrideNews.
func (s *Store) AddFrideNews(ctx context.Context, n FrideNewsItem) error {
	at := n.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	opts := ""
	if len(n.Options) > 0 {
		b, err := json.Marshal(n.Options)
		if err != nil {
			return err
		}
		opts = string(b)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO fride_news (thread, kind, text, at, question, options, details) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		n.Thread, n.Kind, n.Text, at, n.Question, opts, n.Details); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM fride_news WHERE thread = ? AND id NOT IN (SELECT id FROM fride_news WHERE thread = ? ORDER BY id DESC LIMIT ?)`, n.Thread, n.Thread, MaxFrideNews)
	return err
}

// FrideNews lists thread's news, oldest first.
func (s *Store) FrideNews(ctx context.Context, thread int64) ([]FrideNewsItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, thread, kind, text, at, question, options, details FROM fride_news WHERE thread = ? ORDER BY id`, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FrideNewsItem
	for rows.Next() {
		var n FrideNewsItem
		var opts string
		if err := rows.Scan(&n.ID, &n.Thread, &n.Kind, &n.Text, &n.At, &n.Question, &opts, &n.Details); err != nil {
			return nil, err
		}
		if opts != "" {
			if err := json.Unmarshal([]byte(opts), &n.Options); err != nil {
				return nil, err
			}
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// The fride_orphans table keeps the work a thread left on a node that was
// offline (docs/NODES.md, "Failover"): its task, or FrIDE's thread there
// when it had no task yet. Once that node answers again the core closes
// the task, archives it into the vault and removes it there, so that the
// agent there does not go on beside the one that took the work over.

// migrateV15 adds fride_orphans.
func migrateV15(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE fride_orphans (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		thread       INTEGER NOT NULL,             -- fride_threads.id it was part of
		node         TEXT NOT NULL,
		instance     TEXT NOT NULL DEFAULT '',
		fride_thread INTEGER NOT NULL DEFAULT 0,   -- FrIDE's thread there, 0 for none
		task_id      TEXT NOT NULL DEFAULT '',
		created_at   DATETIME NOT NULL
	)`)
	return err
}

// migrateV16 counts a thread's failovers, so that work placed back on
// the node it left gets a FrIDE thread of its own there (#772).
func migrateV16(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE fride_threads ADD COLUMN failovers INTEGER NOT NULL DEFAULT 0`)
	return err
}

// FrideOrphan is one row of fride_orphans.
type FrideOrphan struct {
	ID          int64
	Thread      int64
	Node        string
	Instance    string
	FrideThread int
	TaskID      string
	CreatedAt   time.Time
}

// AddFrideOrphan records work left on a node.
func (s *Store) AddFrideOrphan(ctx context.Context, o FrideOrphan) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO fride_orphans (thread, node, instance, fride_thread, task_id, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		o.Thread, o.Node, o.Instance, o.FrideThread, o.TaskID, time.Now().UTC())
	return err
}

// FrideOrphans lists the work left on nodes, oldest first.
func (s *Store) FrideOrphans(ctx context.Context) ([]FrideOrphan, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, thread, node, instance, fride_thread, task_id, created_at FROM fride_orphans ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FrideOrphan
	for rows.Next() {
		var o FrideOrphan
		if err := rows.Scan(&o.ID, &o.Thread, &o.Node, &o.Instance, &o.FrideThread, &o.TaskID, &o.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// DeleteFrideOrphan forgets work left on a node, once it is cleaned up.
func (s *Store) DeleteFrideOrphan(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM fride_orphans WHERE id = ?`, id)
	return err
}
