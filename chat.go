package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// Chat answers free-form messages with Claude through an Anthropic
// Messages-compatible endpoint (OpenCode Go by default), with the chat
// history from Store and the tools in tools.go.
type Chat struct {
	client     anthropic.Client
	model      string
	store      *Store
	statusFile string
	ratesURL   string // Frankfurter API base, overridden in tests
	wikiURL    string // overrides https://<lang>.wikipedia.org in tests
	tavilyURL  string
	tavilyKey  string // empty: web_search is not offered to the model
	tools      []anthropic.ToolUnionParam
	system     string
	http       *http.Client
}

const (
	userAgent     = "satya-bot"
	maxToolRounds = 5
)

const systemPrompt = `Kamu adalah satya-bot, asisten pribadi di Telegram untuk pemilik VPS trisatya.dev.
Jawab dengan bahasa yang dipakai pengguna, langsung ke inti, dan ringkas kecuali diminta detail.
Tulis teks biasa tanpa Markdown: Telegram menampilkan tanda * dan # apa adanya.
Kamu tidak punya akses internet selain lewat tool di bawah.
- Kondisi VPS atau service di dalamnya (grafana, keycloak, workbench): panggil get_vps_status.
- Fakta umum (tokoh, tempat, sejarah, istilah, sains) yang perlu dipastikan atau mungkin sudah berubah:
  wikipedia_search lalu wikipedia_article, dan sebutkan bahwa sumbernya Wikipedia.
- Kurs mata uang ("harga dollar", "1 SGD berapa rupiah"): panggil get_exchange_rate dan sebutkan
  tanggal kursnya, karena itu kurs referensi ECB harian, bukan kurs real-time bank.
Jangan mengarang angka yang tidak ada di hasil tool.`

const promptWebSearch = `
- Info terkini atau yang tidak ada di Wikipedia (berita, harga, jadwal, rilis produk, cuaca): panggil
  web_search. Sebutkan sumbernya (nama situs atau URL) dan tanggal beritanya kalau ada.
  Satu pencarian biasanya cukup; jangan mengulang pencarian yang sama.`

const promptNoWebSearch = `
- Untuk info terkini di luar tool di atas (berita, harga barang, cuaca), katakan terus terang bahwa
  kamu tidak bisa mengeceknya.`

func NewChat(cfg config, store *Store) *Chat {
	c := &Chat{
		client: anthropic.NewClient(
			option.WithBaseURL(cfg.llmBaseURL),
			option.WithAPIKey(cfg.llmKey),
			option.WithHeader("User-Agent", userAgent),
			option.WithRequestTimeout(2*time.Minute),
		),
		model:      cfg.llmModel,
		store:      store,
		statusFile: cfg.statusFile,
		ratesURL:   "https://api.frankfurter.dev/v1",
		tavilyURL:  "https://api.tavily.com",
		tavilyKey:  cfg.tavilyKey,
		http:       &http.Client{Timeout: 20 * time.Second},
	}
	c.tools, c.system = baseTools, systemPrompt+promptNoWebSearch
	if c.tavilyKey != "" {
		c.tools = append(append([]anthropic.ToolUnionParam{}, baseTools...), webSearchTool)
		c.system = systemPrompt + promptWebSearch
	}
	return c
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
			System:       []anthropic.TextBlockParam{{Text: c.system}},
			Messages:     msgs,
			Tools:        c.tools,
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
			turn = append(turn, anthropic.NewUserMessage(c.runTools(ctx, resp)...))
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

func (c *Chat) runTools(ctx context.Context, resp *anthropic.Message) []anthropic.ContentBlockParamUnion {
	var results []anthropic.ContentBlockParamUnion
	for _, block := range resp.Content {
		use, ok := block.AsAny().(anthropic.ToolUseBlock)
		if !ok {
			continue
		}
		out, isErr := c.runTool(ctx, use.Name, []byte(use.JSON.Input.Raw()))
		slog.Info("tool", "name", use.Name, "error", isErr)
		results = append(results, anthropic.NewToolResultBlock(use.ID, out, isErr))
	}
	return results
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
