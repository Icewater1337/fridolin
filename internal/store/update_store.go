package store

import (
	"context"
	"database/sql"
	"time"
)

// Updates: what runs and the bridge tell the owner unasked (a scheduled
// agent's report, FrIDE's news, a brain's progress ping), kept for the
// app's Updates tab in place of a WhatsApp message (docs/APP.md,
// "Updates"). The newest MaxUpdates are kept.

// migrateV19 adds updates.
func migrateV19(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE updates (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		created_at DATETIME NOT NULL,
		brain      TEXT NOT NULL DEFAULT '',
		kind       TEXT NOT NULL,              -- what sent it: agent, fride, node-agent, errand, housekeeping, brain, bridge
		source     TEXT NOT NULL DEFAULT '',   -- its name: the agent, "FrIDE #12"
		text       TEXT NOT NULL,
		link       TEXT NOT NULL DEFAULT '',   -- the app's or GitHub's address of what it is about
		alert      INTEGER NOT NULL DEFAULT 0, -- a failure the owner should hear of now
		read       INTEGER NOT NULL DEFAULT 0
	)`)
	return err
}

// MaxUpdates is how many updates are kept.
const MaxUpdates = 500

// Update is one row of updates.
type Update struct {
	ID     int64
	At     time.Time
	Brain  string
	Kind   string
	Source string
	Text   string
	Link   string
	Alert  bool
	Read   bool
}

// AddUpdate keeps u, unread, and forgets the oldest beyond MaxUpdates.
func (s *Store) AddUpdate(ctx context.Context, u Update) (int64, error) {
	if u.At.IsZero() {
		u.At = time.Now()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO updates (created_at, brain, kind, source, text, link, alert) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		u.At.UTC(), u.Brain, u.Kind, u.Source, u.Text, u.Link, u.Alert)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM updates WHERE id <= ?`, id-MaxUpdates)
	return id, err
}

// Updates is the newest limit updates, newest first, and how many are unread.
func (s *Store) Updates(ctx context.Context, limit int) ([]Update, int, error) {
	var unread int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM updates WHERE read = 0`).Scan(&unread); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, created_at, brain, kind, source, text, link, alert, read FROM updates ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Update
	for rows.Next() {
		var u Update
		if err := rows.Scan(&u.ID, &u.At, &u.Brain, &u.Kind, &u.Source, &u.Text, &u.Link, &u.Alert, &u.Read); err != nil {
			return nil, 0, err
		}
		out = append(out, u)
	}
	return out, unread, rows.Err()
}

// ReadUpdates marks every update up to id read.
func (s *Store) ReadUpdates(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE updates SET read = 1 WHERE id <= ? AND read = 0`, id)
	return err
}
