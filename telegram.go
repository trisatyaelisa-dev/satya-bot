package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Telegram is a minimal Bot API client: just the three methods this bot uses.
// Every call is POST https://api.telegram.org/bot<token>/<method> with a JSON
// body, and every response is {"ok": bool, "result": ..., "description": ...}.
type Telegram struct {
	baseURL string // "https://api.telegram.org/bot<token>"
	http    *http.Client
}

func NewTelegram(token string) *Telegram {
	return &Telegram{
		baseURL: "https://api.telegram.org/bot" + token,
		// Longer than the getUpdates long-poll timeout, so a quiet poll is not
		// cut off by the client.
		http: &http.Client{Timeout: pollTimeout + 15*time.Second},
	}
}

type Update struct {
	UpdateID int64    `json:"update_id"`
	Message  *Message `json:"message"`
}

type Message struct {
	Chat Chat   `json:"chat"`
	Text string `json:"text"`
}

type Chat struct {
	ID int64 `json:"id"`
}

const pollTimeout = 30 * time.Second

// GetUpdates long-polls: Telegram holds the request open until a message
// arrives or the timeout passes. offset acknowledges every update below it.
func (t *Telegram) GetUpdates(ctx context.Context, offset int64) ([]Update, error) {
	var updates []Update
	err := t.call(ctx, "getUpdates", map[string]any{
		"offset":          offset,
		"timeout":         int(pollTimeout.Seconds()),
		"allowed_updates": []string{"message"},
	}, &updates)
	return updates, err
}

func (t *Telegram) SendMessage(ctx context.Context, chatID int64, text string) error {
	return t.call(ctx, "sendMessage", map[string]any{
		"chat_id": chatID,
		"text":    text,
	}, nil)
}

func (t *Telegram) GetMe(ctx context.Context) (string, error) {
	var me struct {
		Username string `json:"username"`
	}
	err := t.call(ctx, "getMe", nil, &me)
	return me.Username, err
}

func (t *Telegram) call(ctx context.Context, method string, params, result any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.baseURL+"/"+method, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%s: %w", method, stripURL(err))
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := t.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", method, stripURL(err))
	}
	defer resp.Body.Close()

	var env struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		Description string          `json:"description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return fmt.Errorf("%s: HTTP %d: %w", method, resp.StatusCode, err)
	}
	if !env.OK {
		return fmt.Errorf("%s: HTTP %d: %s", method, resp.StatusCode, env.Description)
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(env.Result, result)
}

// stripURL drops the request URL from net/http errors, because the URL holds
// the bot token and these errors end up in logs.
func stripURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s request: %w", ue.Op, ue.Err)
	}
	return err
}
