package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	_ "modernc.org/sqlite"
)

// Store keeps chat history in SQLite. A chat has a sequence of
// conversations; /reset starts a new one and only the newest is sent to the
// model. Old conversations stay in the database.
//
// Each message is stored as the exact JSON the API received, because thinking
// and tool_use blocks must be sent back unchanged on the next request.
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS conversations (
	id         INTEGER PRIMARY KEY,
	chat_id    INTEGER NOT NULL,
	started_at TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS conversations_chat ON conversations (chat_id, id);

CREATE TABLE IF NOT EXISTS messages (
	id              INTEGER PRIMARY KEY,
	conversation_id INTEGER NOT NULL REFERENCES conversations (id),
	role            TEXT    NOT NULL,
	content_json    TEXT    NOT NULL,
	created_at      TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS messages_conversation ON messages (conversation_id, id);

CREATE TABLE IF NOT EXISTS usage (
	id            INTEGER PRIMARY KEY,
	created_at    TEXT    NOT NULL,
	model         TEXT    NOT NULL,
	input_tokens  INTEGER NOT NULL,
	output_tokens INTEGER NOT NULL,
	cache_read    INTEGER NOT NULL,
	cache_write   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS usage_created ON usage (created_at);

CREATE TABLE IF NOT EXISTS tool_credits (
	id         INTEGER PRIMARY KEY,
	created_at TEXT    NOT NULL,
	service    TEXT    NOT NULL,
	tool       TEXT    NOT NULL,
	credits    REAL    NOT NULL
);
CREATE INDEX IF NOT EXISTS tool_credits_created ON tool_credits (service, created_at);
`

func OpenStore(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; the bot handles one message at a time
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema in %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Conversation returns the chat's current conversation and its messages,
// creating the conversation on first use. When the last message is older than
// idle (and idle > 0), it starts a new conversation instead, so a question the
// next day does not drag yesterday's whole chat along.
func (s *Store) Conversation(ctx context.Context, chatID int64, idle time.Duration) (int64, []anthropic.MessageParam, error) {
	var convID int64
	var last sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT c.id, (SELECT max(m.created_at) FROM messages m WHERE m.conversation_id = c.id)
		FROM conversations c WHERE c.chat_id = ? ORDER BY c.id DESC LIMIT 1`, chatID).Scan(&convID, &last)
	switch {
	case err == sql.ErrNoRows:
		convID, err = s.Reset(ctx, chatID)
	case err == nil && idle > 0 && last.Valid:
		if t, perr := time.Parse(time.RFC3339, last.String); perr == nil && time.Since(t) > idle {
			convID, err = s.Reset(ctx, chatID)
		}
	}
	if err != nil {
		return 0, nil, err
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT content_json FROM messages WHERE conversation_id = ? ORDER BY id`, convID)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var msgs []anthropic.MessageParam
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return 0, nil, err
		}
		var m anthropic.MessageParam
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return 0, nil, fmt.Errorf("decode stored message: %w", err)
		}
		msgs = append(msgs, m)
	}
	return convID, msgs, rows.Err()
}

// Reset starts a new conversation for the chat.
func (s *Store) Reset(ctx context.Context, chatID int64) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO conversations (chat_id, started_at) VALUES (?, ?)`, chatID, now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// AppendTurn saves one completed exchange (user message, any tool rounds,
// final answer) in a single transaction, so a failed request never leaves a
// half turn, such as a tool_use without its tool_result, in the history.
func (s *Store) AppendTurn(ctx context.Context, convID int64, msgs []anthropic.MessageParam) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, m := range msgs {
		raw, err := json.Marshal(m)
		if err != nil {
			return err
		}
		role := ""
		if r := m.GetRole(); r != nil {
			role = *r
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO messages (conversation_id, role, content_json, created_at) VALUES (?, ?, ?, ?)`,
			convID, role, string(raw), now()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Usage is a sum of token counts over some period.
type Usage struct {
	Requests, Input, Output, CacheRead, CacheWrite int64
}

func (s *Store) AddUsage(ctx context.Context, model string, in, out, cacheRead, cacheWrite int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO usage (created_at, model, input_tokens, output_tokens, cache_read, cache_write) VALUES (?, ?, ?, ?, ?, ?)`,
		now(), model, in, out, cacheRead, cacheWrite)
	return err
}

func (s *Store) UsageSince(ctx context.Context, since time.Time) (Usage, error) {
	var u Usage
	err := s.db.QueryRowContext(ctx, `
		SELECT count(*), coalesce(sum(input_tokens),0), coalesce(sum(output_tokens),0),
		       coalesce(sum(cache_read),0), coalesce(sum(cache_write),0)
		FROM usage WHERE created_at >= ?`, since.UTC().Format(time.RFC3339)).
		Scan(&u.Requests, &u.Input, &u.Output, &u.CacheRead, &u.CacheWrite)
	return u, err
}

// AddCredits records credits the bot spent on a metered third-party tool.
func (s *Store) AddCredits(ctx context.Context, service, tool string, credits float64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO tool_credits (created_at, service, tool, credits) VALUES (?, ?, ?, ?)`,
		now(), service, tool, credits)
	return err
}

// CreditsSince sums credits per tool for one service since a time.
func (s *Store) CreditsSince(ctx context.Context, service string, since time.Time) (total float64, calls map[string]int, err error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT tool, count(*), coalesce(sum(credits),0) FROM tool_credits
		WHERE service = ? AND created_at >= ? GROUP BY tool`, service, since.UTC().Format(time.RFC3339))
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	calls = map[string]int{}
	for rows.Next() {
		var tool string
		var n int
		var c float64
		if err := rows.Scan(&tool, &n, &c); err != nil {
			return 0, nil, err
		}
		calls[tool] = n
		total += c
	}
	return total, calls, rows.Err()
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }
