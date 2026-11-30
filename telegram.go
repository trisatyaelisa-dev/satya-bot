package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf16"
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
	Chat     TgChat      `json:"chat"`
	Text     string      `json:"text"`
	Caption  string      `json:"caption"`
	Photo    []PhotoSize `json:"photo"`
	Document *Document   `json:"document"`
}

type PhotoSize struct {
	FileID   string `json:"file_id"`
	FileSize int64  `json:"file_size"`
	Width    int    `json:"width"`
}

type Document struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type TgChat struct {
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

// SendLongMessage splits text that is over the sendMessage limit
// ("1-4096 characters after entities parsing") into several messages.
func (t *Telegram) SendLongMessage(ctx context.Context, chatID int64, text string) error {
	for _, part := range splitMessage(text, maxMessageLen) {
		if err := t.SendMessage(ctx, chatID, part); err != nil {
			return err
		}
	}
	return nil
}

// SendTyping shows "typing..." in the chat. Telegram clears it after about 5
// seconds or when the bot's next message arrives.
func (t *Telegram) SendTyping(ctx context.Context, chatID int64) error {
	return t.call(ctx, "sendChatAction", map[string]any{
		"chat_id": chatID,
		"action":  "typing",
	}, nil)
}

const maxMessageLen = 4096

// splitMessage cuts text into parts of at most limit UTF-16 code units,
// preferring to break at a newline, then a space. UTF-16 is counted rather
// than runes so that emoji (two units each) cannot push a part over the
// limit if Telegram counts that way.
func splitMessage(text string, limit int) []string {
	var parts []string
	for utf16Len(text) > limit {
		cut := prefixWithin(text, limit)
		if i := strings.LastIndex(text[:cut], "\n"); i > cut/2 {
			cut = i + 1
		} else if i := strings.LastIndex(text[:cut], " "); i > cut/2 {
			cut = i + 1
		}
		parts = append(parts, strings.TrimRight(text[:cut], "\n "))
		text = text[cut:]
	}
	if strings.TrimSpace(text) != "" || len(parts) == 0 {
		parts = append(parts, strings.TrimRight(text, "\n "))
	}
	return parts
}

// prefixWithin returns the byte length of the longest prefix of s that is at
// most limit UTF-16 code units.
func prefixWithin(s string, limit int) int {
	units := 0
	for i, r := range s {
		n := utf16.RuneLen(r)
		if n < 0 {
			n = 1
		}
		if units+n > limit {
			return i
		}
		units += n
	}
	return len(s)
}

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// SetMyCommands sets the command menu Telegram clients show for this bot.
func (t *Telegram) SetMyCommands(ctx context.Context, cmds []BotCommand) error {
	return t.call(ctx, "setMyCommands", map[string]any{"commands": cmds}, nil)
}

// Download fetches a file the user sent, via getFile and the file URL
// https://api.telegram.org/file/bot<token>/<file_path>.
func (t *Telegram) Download(ctx context.Context, fileID string, maxBytes int64) ([]byte, error) {
	var f struct {
		FilePath string `json:"file_path"`
		FileSize int64  `json:"file_size"`
	}
	if err := t.call(ctx, "getFile", map[string]any{"file_id": fileID}, &f); err != nil {
		return nil, err
	}
	if f.FileSize > maxBytes {
		return nil, fmt.Errorf("file %d bytes, limit %d", f.FileSize, maxBytes)
	}
	fileURL := strings.Replace(t.baseURL, "/bot", "/file/bot", 1) + "/" + f.FilePath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
	if err != nil {
		return nil, stripURL(err)
	}
	resp, err := t.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download: %w", stripURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("download: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file over %d bytes", maxBytes)
	}
	return data, nil
}

// SendPhoto sends an image by URL; Telegram downloads it.
func (t *Telegram) SendPhoto(ctx context.Context, chatID int64, photoURL, caption string) error {
	return t.call(ctx, "sendPhoto", map[string]any{
		"chat_id": chatID,
		"photo":   photoURL,
		"caption": caption,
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
