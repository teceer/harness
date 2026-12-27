package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

var bgctx = context.Background()

// Tx is a read-modify-write view used inside Store.Tx.
type Tx struct{ c *sql.Conn }

func (t *Tx) Get(id string) (Session, bool, error) {
	se, err := scan(t.c.QueryRowContext(bgctx, `SELECT `+selectCols+` FROM sessions WHERE session_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, false, nil
	}
	return se, err == nil, err
}

func (t *Tx) ByPane(pane string) ([]Session, error) {
	rows, err := t.c.QueryContext(bgctx, `SELECT `+selectCols+` FROM sessions WHERE tmux_pane = ?`, pane)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		se, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, se)
	}
	return out, rows.Err()
}

// Put inserts or fully replaces a row.
func (t *Tx) Put(s Session) error {
	now := time.Now()
	if s.CreatedAt.IsZero() {
		s.CreatedAt = now
	}
	if s.UpdatedAt.IsZero() {
		s.UpdatedAt = now
	}
	if s.StatusSince.IsZero() {
		s.StatusSince = now
	}
	var archived, message int64
	if !s.ArchivedAt.IsZero() {
		archived = s.ArchivedAt.Unix()
	}
	if !s.MessageAt.IsZero() {
		message = s.MessageAt.Unix()
	}
	_, err := t.c.ExecContext(bgctx, `INSERT OR REPLACE INTO sessions (`+cols+`)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		s.ID, s.Profile, s.ConfigDir, s.Cwd, s.TranscriptPath, s.Name, s.Title, s.Status, s.Detail,
		s.LastPrompt, s.LastMessage, s.TmuxPane, s.PID,
		s.CreatedAt.Unix(), s.UpdatedAt.Unix(), s.StatusSince.Unix(), archived, message)
	if err != nil {
		return err
	}
	if s.Prompt.ID == "" {
		return t.deletePrompt(s.ID)
	}
	b, err := json.Marshal(s.Prompt)
	if err != nil {
		return err
	}
	_, err = t.c.ExecContext(bgctx, `INSERT OR REPLACE INTO prompts (session_id, prompt) VALUES (?,?)`, s.ID, string(b))
	return err
}

func (t *Tx) deletePrompt(id string) error {
	_, err := t.c.ExecContext(bgctx, `DELETE FROM prompts WHERE session_id = ?`, id)
	return err
}

func (t *Tx) Delete(id string) error {
	_, err := t.c.ExecContext(bgctx, `DELETE FROM sessions WHERE session_id = ?`, id)
	if err != nil {
		return err
	}
	return t.deletePrompt(id)
}

// SetStatus changes the status, resetting StatusSince only on a real change.
func (s *Session) SetStatus(status string, now time.Time) {
	if s.Status != status {
		s.Status = status
		s.StatusSince = now
	}
}
