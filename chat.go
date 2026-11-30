package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// Chat answers free-form messages with Claude through an Anthropic
// Messages-compatible endpoint (OpenCode Go by default), with the chat
// history from Store and one tool, get_vps_status.
type Chat struct {
	client     anthropic.Client
	model      string
	store      *Store
	statusFile string
}

const (
	userAgent     = "satya-bot"
	maxToolRounds = 5
)

const systemPrompt = `Kamu adalah satya-bot, asisten pribadi di Telegram untuk pemilik VPS trisatya.dev.
Jawab dengan bahasa yang dipakai pengguna, langsung ke inti, dan ringkas kecuali diminta detail.
Tulis teks biasa tanpa Markdown: Telegram menampilkan tanda * dan # apa adanya.
Kalau pertanyaan menyangkut kondisi VPS atau service di dalamnya (grafana, keycloak, workbench),
panggil get_vps_status dan jawab dari datanya. Jangan mengarang angka yang tidak ada di data.`

var vpsStatusTool = anthropic.ToolParam{
	Name: "get_vps_status",
	Description: anthropic.String("Baca status VPS terbaru: uptime, memori, load, jumlah container, " +
		"dan status up/down tiap service beserta waktu respons. Data diperbarui tiap menit."),
	InputSchema: anthropic.ToolInputSchemaParam{Properties: map[string]any{}},
}

func NewChat(cfg config, store *Store) *Chat {
	return &Chat{
		client: anthropic.NewClient(
			option.WithBaseURL(cfg.llmBaseURL),
			option.WithAPIKey(cfg.llmKey),
			option.WithHeader("User-Agent", userAgent),
			option.WithRequestTimeout(2*time.Minute),
		),
		model:      cfg.llmModel,
		store:      store,
		statusFile: cfg.statusFile,
	}
}

// Reply runs one exchange: the user's text, as many tool rounds as the model
// asks for (up to maxToolRounds), and the final answer. The exchange is saved
// only when it completes.
func (c *Chat) Reply(ctx context.Context, chatID int64, text string) (string, error) {
	convID, history, err := c.store.Conversation(ctx, chatID)
	if err != nil {
		return "", fmt.Errorf("load history: %w", err)
	}

	turn := []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(text))}
	for range maxToolRounds {
		msgs := make([]anthropic.MessageParam, 0, len(history)+len(turn))
		msgs = append(append(msgs, history...), turn...)

		resp, err := c.client.Messages.New(ctx, anthropic.MessageNewParams{
			Model:        c.model,
			MaxTokens:    16000,
			System:       []anthropic.TextBlockParam{{Text: systemPrompt}},
			Messages:     msgs,
			Tools:        []anthropic.ToolUnionParam{{OfTool: &vpsStatusTool}},
			CacheControl: anthropic.NewCacheControlEphemeralParam(),
		},
			// OpenCode Go asks clients to send a stable session id.
			option.WithHeader("x-opencode-session", fmt.Sprintf("satya-bot-%d", convID)),
		)
		if err != nil {
			return "", err
		}
		turn = append(turn, resp.ToParam())

		switch resp.StopReason {
		case anthropic.StopReasonToolUse:
			turn = append(turn, anthropic.NewUserMessage(c.runTools(resp)...))
			continue
		case anthropic.StopReasonRefusal:
			// Not saved: a refused turn would only weigh on later requests.
			return fmt.Sprintf("Model menolak menjawab (kategori: %s). Coba ubah pertanyaannya, atau /reset.",
				resp.StopDetails.Category), nil
		}

		answer := textOf(resp)
		if resp.StopReason == anthropic.StopReasonMaxTokens {
			answer += "\n\n[jawaban terpotong: batas panjang tercapai]"
		}
		if answer == "" {
			answer = "(model tidak memberi jawaban teks)"
		}
		if err := c.store.AppendTurn(ctx, convID, turn); err != nil {
			return "", fmt.Errorf("save history: %w", err)
		}
		return answer, nil
	}
	return "", errors.New("model meminta tool lebih dari batas, jawaban dibatalkan")
}

func (c *Chat) runTools(resp *anthropic.Message) []anthropic.ContentBlockParamUnion {
	var results []anthropic.ContentBlockParamUnion
	for _, block := range resp.Content {
		use, ok := block.AsAny().(anthropic.ToolUseBlock)
		if !ok {
			continue
		}
		out, isErr := c.runTool(use.Name)
		results = append(results, anthropic.NewToolResultBlock(use.ID, out, isErr))
	}
	return results
}

func (c *Chat) runTool(name string) (string, bool) {
	if name != vpsStatusTool.Name {
		return "unknown tool: " + name, true
	}
	raw, err := os.ReadFile(c.statusFile)
	if err != nil {
		return "status.json tidak bisa dibaca: " + err.Error(), true
	}
	var s Status
	if err := json.Unmarshal(raw, &s); err != nil {
		return "status.json rusak: " + err.Error(), true
	}
	return fmt.Sprintf("Sekarang %s. Data diambil %s lalu.\n%s",
		time.Now().UTC().Format(time.RFC3339), time.Since(s.UpdatedAt).Round(time.Second), raw), false
}

func textOf(resp *anthropic.Message) string {
	var parts []string
	for _, block := range resp.Content {
		if t, ok := block.AsAny().(anthropic.TextBlock); ok && strings.TrimSpace(t.Text) != "" {
			parts = append(parts, strings.TrimSpace(t.Text))
		}
	}
	return strings.Join(parts, "\n\n")
}
