// satya-bot is a personal Telegram bot for one chat.
//
// Two loops run side by side:
//   - watch reads status.json every CHECK_INTERVAL and messages the chat when
//     a service goes down or recovers, or when status.json stops updating.
//   - poll long-polls Telegram for messages from that same chat: commands
//     (/status, /reset) are handled here, anything else goes to Claude.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

type config struct {
	token         string
	chatID        int64
	statusFile    string
	checkInterval time.Duration
	staleAfter    time.Duration

	dbPath     string
	llmKey     string // empty disables chat; commands still work
	llmBaseURL string
	llmModel   string

	conversationIdle time.Duration

	workbenchURL string
	workbenchKey string // empty: no workbench tools
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		slog.Error("config", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	tg := NewTelegram(cfg.token)
	name, err := tg.GetMe(ctx)
	if err != nil {
		slog.Error("telegram getMe, is TELEGRAM_BOT_TOKEN right?", "err", err)
		os.Exit(1)
	}

	var chat *Chat
	if cfg.llmKey != "" {
		store, err := OpenStore(cfg.dbPath)
		if err != nil {
			slog.Error("open database", "path", cfg.dbPath, "err", err)
			os.Exit(1)
		}
		defer store.Close()
		chat = NewChat(cfg, store)
		if cfg.workbenchKey != "" {
			wb := NewWorkbench(cfg.workbenchURL, cfg.workbenchKey)
			if err := wb.Start(ctx); err != nil {
				// Not fatal: the bot works without workbench tools.
				slog.Error("workbench", "url", cfg.workbenchURL, "err", err)
			} else {
				chat.UseWorkbench(wb)
				defer wb.Close()
			}
		}
	}
	slog.Info("started", "bot", name, "chat_id", cfg.chatID, "status_file", cfg.statusFile,
		"workbench", chat != nil && chat.wb != nil,
		"chat", chat != nil, "model", cfg.llmModel, "db", cfg.dbPath)

	if err := tg.SetMyCommands(ctx, commands); err != nil {
		slog.Warn("setMyCommands", "err", err) // menu only; the bot works without it
	}

	var wg sync.WaitGroup
	wg.Go(func() { watch(ctx, tg, cfg) })
	wg.Go(func() { poll(ctx, tg, cfg, chat) })
	wg.Wait()
	slog.Info("stopped")
}

func loadConfig() (config, error) {
	cfg := config{
		token:         os.Getenv("TELEGRAM_BOT_TOKEN"),
		statusFile:    envOr("STATUS_FILE", "/status/status.json"),
		checkInterval: time.Minute,
		staleAfter:    3 * time.Minute,
		dbPath:        envOr("DB_PATH", "/data/bot.db"),
		llmKey:        os.Getenv("OPENCODE_API_KEY"),
		llmBaseURL:    envOr("LLM_BASE_URL", "https://opencode.ai/inference/go/anthropic"),
		llmModel:      envOr("LLM_MODEL", "claude-haiku-5-5"),

		conversationIdle: 3 * time.Hour,

		workbenchURL: envOr("WORKBENCH_URL", "https://mcp.trisatya.dev/mcp"),
		workbenchKey: os.Getenv("WORKBENCH_API_KEY"),
	}
	if cfg.token == "" {
		return cfg, fmt.Errorf("TELEGRAM_BOT_TOKEN is empty")
	}
	id, err := strconv.ParseInt(os.Getenv("TELEGRAM_CHAT_ID"), 10, 64)
	if err != nil {
		return cfg, fmt.Errorf("TELEGRAM_CHAT_ID: %w", err)
	}
	cfg.chatID = id
	for env, dst := range map[string]*time.Duration{
		"CHECK_INTERVAL":    &cfg.checkInterval,
		"STALE_AFTER":       &cfg.staleAfter,
		"CONVERSATION_IDLE": &cfg.conversationIdle,
	} {
		if v := os.Getenv(env); v != "" {
			if *dst, err = time.ParseDuration(v); err != nil {
				return cfg, fmt.Errorf("%s: %w", env, err)
			}
		}
	}
	return cfg, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// watch keeps the last state it managed to report. When a send fails, the
// state is left as it was, so the same alert is retried on the next tick.
func watch(ctx context.Context, tg *Telegram, cfg config) {
	var (
		last        Status // last reported status; zero until the first read
		unavailable bool   // status.json missing, broken or stale, and reported
	)
	send := func(text string) bool {
		if err := tg.SendMessage(ctx, cfg.chatID, text); err != nil {
			slog.Error("send alert", "err", err)
			return false
		}
		return true
	}

	if s, err := ReadStatus(cfg.statusFile); err == nil && send("satya-bot aktif\n\n"+Summary(s, time.Now())) {
		last = s
	}

	ticker := time.NewTicker(cfg.checkInterval)
	defer ticker.Stop()
	for {
		check(cfg, &last, &unavailable, send)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func check(cfg config, last *Status, unavailable *bool, send func(string) bool) {
	s, err := ReadStatus(cfg.statusFile)
	problem := ""
	switch {
	case err != nil:
		problem = "status.json tidak bisa dibaca: " + err.Error()
	case time.Since(s.UpdatedAt) > cfg.staleAfter:
		problem = fmt.Sprintf("status.json tidak update sejak %s (cron status.sh mati?)",
			s.UpdatedAt.Format(time.RFC3339))
	}

	if problem != "" {
		if !*unavailable && send("WARN "+problem) {
			*unavailable = true
		}
		return
	}
	if *unavailable && send("OK status.json update lagi") {
		*unavailable = false
	}

	changes := Changes(*last, s)
	if len(changes) == 0 || send(strings.Join(changes, "\n")) {
		*last = s
	}
}

func poll(ctx context.Context, tg *Telegram, cfg config, chat *Chat) {
	var offset int64
	for ctx.Err() == nil {
		updates, err := tg.GetUpdates(ctx, offset)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("getUpdates", "err", err)
				sleep(ctx, 5*time.Second)
			}
			continue
		}
		for _, u := range updates {
			offset = u.UpdateID + 1
			if u.Message == nil {
				continue
			}
			if u.Message.Chat.ID != cfg.chatID {
				slog.Warn("ignoring message from unknown chat", "chat_id", u.Message.Chat.ID)
				continue
			}
			text := handle(ctx, tg, cfg, chat, u.Message)
			if err := tg.SendLongMessage(ctx, cfg.chatID, text); err != nil {
				slog.Error("send reply", "err", err)
			}
		}
	}
}

const helpText = `Perintah:
/ask <pertanyaan>  tanya Claude, misalnya: /ask berapa kurs dollar hari ini?
/riset <topik>     riset teliti: banyak sumber, dicocokkan, dengan tingkat keyakinan (lebih lambat, lebih banyak kuota)
/status            ringkasan status VPS
/reset             mulai percakapan baru dengan Claude (riwayat lama tetap tersimpan)
/usage             pemakaian token dan sisa kuota
/help              daftar perintah ini

Kirim foto atau PDF untuk dibaca Claude; tulis pertanyaannya di caption.
Percakapan otomatis mulai baru kalau tidak ada /ask selama 3 jam.`

// commands is the menu Telegram shows when the user types "/".
var commands = []BotCommand{
	{"ask", "Tanya Claude: /ask <pertanyaan>"},
	{"riset", "Riset teliti dari banyak sumber: /riset <topik>"},
	{"status", "Ringkasan status VPS"},
	{"reset", "Mulai percakapan baru dengan Claude"},
	{"usage", "Pemakaian token dan sisa kuota"},
	{"help", "Daftar perintah"},
}

// handle turns one incoming message into the reply text. Only /ask reaches
// the model, so a stray message never spends quota.
func handle(ctx context.Context, tg *Telegram, cfg config, chat *Chat, msg *Message) string {
	if len(msg.Photo) > 0 || msg.Document != nil {
		return handleMedia(ctx, tg, cfg, chat, msg)
	}
	text := msg.Text
	// In groups a command can arrive as "/status@satya_bot". Stickers and
	// photos arrive with empty text.
	first, rest, _ := strings.Cut(strings.TrimSpace(text), " ")
	cmd, _, _ := strings.Cut(first, "@")
	rest = strings.TrimSpace(rest)
	switch cmd {
	case "/status":
		s, err := ReadStatus(cfg.statusFile)
		if err != nil {
			return "status.json tidak bisa dibaca: " + err.Error()
		}
		return Summary(s, time.Now())
	case "/start", "/help":
		return helpText
	case "/ask", "/riset", "/reset", "/usage":
		// handled below, both need the chat
	case "":
		return "Saya hanya bisa membaca pesan teks."
	default:
		return "Untuk bertanya ke Claude, awali dengan /ask, misalnya:\n/ask " + clip(text, 200) + "\n\n" + helpText
	}

	if chat == nil {
		return "Chat belum aktif: OPENCODE_API_KEY belum diisi.\n\n" + helpText
	}
	if cmd == "/usage" {
		return usageReport(ctx, chat)
	}
	if cmd == "/reset" {
		if _, err := chat.store.Reset(ctx, cfg.chatID); err != nil {
			slog.Error("reset", "err", err)
			return "Gagal memulai percakapan baru: " + err.Error()
		}
		return "Percakapan baru dimulai."
	}
	if rest == "" {
		return "Tulis pertanyaannya setelah " + cmd + ", misalnya: " + cmd + " siapa penemu telepon?"
	}
	m := normal
	if cmd == "/riset" {
		m = research
	}

	stopTyping := keepTyping(ctx, tg, cfg.chatID)
	box := &photoBox{}
	answer, err := chat.ReplyBlocks(withPhotoBox(ctx, box), cfg.chatID, m, anthropic.NewTextBlock(rest))
	stopTyping()
	if err != nil {
		slog.Error("chat", "err", err)
		return "Gagal mendapat jawaban: " + err.Error()
	}
	return sendPhotos(ctx, tg, cfg.chatID, box, answer)
}

// maxMediaBytes caps photos and PDFs. They stay in the conversation and are
// sent again with every follow-up question, so big files cost quota each time.
const maxMediaBytes = 5 << 20

// handleMedia sends a photo or a PDF to Claude with its caption as the
// question. Sending a file is deliberate, so it needs no /ask.
func handleMedia(ctx context.Context, tg *Telegram, cfg config, chat *Chat, msg *Message) string {
	if chat == nil {
		return "Chat belum aktif: OPENCODE_API_KEY belum diisi."
	}
	question := strings.TrimSpace(msg.Caption)
	if c, rest, ok := strings.Cut(question, " "); ok && strings.HasPrefix(c, "/ask") {
		question = strings.TrimSpace(rest)
	} else if strings.HasPrefix(question, "/ask") {
		question = ""
	}

	var fileID, mediaType string
	switch {
	case len(msg.Photo) > 0:
		// Telegram sends several sizes; the last is the largest. Telegram
		// re-encodes photos as JPEG.
		fileID, mediaType = msg.Photo[len(msg.Photo)-1].FileID, "image/jpeg"
		if question == "" {
			question = "Jelaskan gambar ini."
		}
	case msg.Document.MimeType == "application/pdf":
		fileID, mediaType = msg.Document.FileID, "application/pdf"
		if question == "" {
			question = "Ringkas dokumen ini."
		}
	case strings.HasPrefix(msg.Document.MimeType, "image/"):
		switch msg.Document.MimeType {
		case "image/jpeg", "image/png", "image/gif", "image/webp":
			fileID, mediaType = msg.Document.FileID, msg.Document.MimeType
		default:
			return "Format gambar " + msg.Document.MimeType + " belum didukung. Kirim JPEG, PNG, GIF, atau WebP."
		}
		if question == "" {
			question = "Jelaskan gambar ini."
		}
	default:
		return "Saya bisa membaca foto, gambar (JPEG/PNG/GIF/WebP), dan PDF. File " + msg.Document.MimeType + " belum didukung."
	}
	if msg.Document != nil && msg.Document.FileSize > maxMediaBytes {
		return fmt.Sprintf("File terlalu besar (%.1f MB). Batasnya %d MB.", float64(msg.Document.FileSize)/(1<<20), maxMediaBytes>>20)
	}

	stopTyping := keepTyping(ctx, tg, cfg.chatID)
	defer stopTyping()
	data, err := tg.Download(ctx, fileID, maxMediaBytes)
	if err != nil {
		slog.Error("download media", "err", err)
		return "Gagal mengunduh file: " + err.Error()
	}
	b64 := base64.StdEncoding.EncodeToString(data)
	var block anthropic.ContentBlockParamUnion
	if mediaType == "application/pdf" {
		block = anthropic.NewDocumentBlock(anthropic.Base64PDFSourceParam{Data: b64})
	} else {
		block = anthropic.NewImageBlockBase64(mediaType, b64)
	}
	answer, err := chat.ReplyBlocks(ctx, cfg.chatID, normal, block, anthropic.NewTextBlock(question))
	if err != nil {
		slog.Error("chat media", "err", err)
		return "Gagal mendapat jawaban: " + err.Error()
	}
	return answer
}

// usageReport answers /usage: use, limit and what is left for each key the
// bot depends on.
func usageReport(ctx context.Context, chat *Chat) string {
	nowWIB := time.Now().In(wib)
	day := time.Date(nowWIB.Year(), nowWIB.Month(), nowWIB.Day(), 0, 0, 0, 0, wib)
	month := time.Date(nowWIB.Year(), nowWIB.Month(), 1, 0, 0, 0, 0, wib)
	var b strings.Builder

	fmt.Fprintf(&b, "Claude (%s, OPENCODE_API_KEY)\n", chat.model)
	if q, err := chat.GoQuota(ctx); err != nil {
		fmt.Fprintf(&b, "- kuota OpenCode Go tidak bisa dibaca: %s\n", err)
	} else if q != "" {
		b.WriteString(q)
	}
	for _, p := range []struct {
		label string
		since time.Time
	}{{"hari ini", day}, {"bulan ini", month}} {
		u, err := chat.store.UsageSince(ctx, p.since)
		if err != nil {
			fmt.Fprintf(&b, "- token %s: gagal dibaca: %s\n", p.label, err)
			continue
		}
		fmt.Fprintf(&b, "- token %s: %d request, input %s (cache %s), output %s\n", p.label, u.Requests,
			tokens(u.Input+u.CacheRead+u.CacheWrite), tokens(u.CacheRead), tokens(u.Output))
	}

	b.WriteString("\nTavily (key disimpan di workbench)\n")
	if total, calls, err := chat.store.CreditsSince(ctx, "tavily", month); err == nil {
		fmt.Fprintf(&b, "- dipakai bot bulan ini: %.1f kredit (%d search, %d extract), hitungan bot\n",
			total, calls["tavily_search"], calls["tavily_extract"])
	}
	b.WriteString(tavilyUsage(ctx, chat))
	b.WriteString("- catatan: API Tavily bisa tertinggal (sempat 0 saat dashboard 9). Angka resmi ada di app.tavily.com\n")

	b.WriteString("\nWorkbench (WORKBENCH_API_KEY)\n")
	if chat.wb != nil {
		b.WriteString("- terhubung, tanpa kuota\n")
	} else {
		b.WriteString("- tidak terhubung\n")
	}

	b.WriteString("\nTanpa kuota: Telegram, kurs ECB (Frankfurter)")
	return b.String()
}

// tavilyUsage asks workbench's tavily_usage tool for the key's credits.
func tavilyUsage(ctx context.Context, chat *Chat) string {
	if chat.wb == nil {
		return "- tidak bisa dicek: workbench tidak terhubung\n"
	}
	out, isErr := chat.wb.Run(ctx, "wb_execute_tools", []byte(`{"executions":[{"tool":"tavily_usage"}]}`))
	if isErr {
		return "- gagal dibaca: " + clip(out, 200) + "\n"
	}
	var res struct {
		Results []struct {
			Error  string `json:"error"`
			Result struct {
				Key struct {
					Usage        int  `json:"usage"`
					Limit        *int `json:"limit"`
					Remaining    *int `json:"remaining"`
					SearchUsage  int  `json:"search_usage"`
					ExtractUsage int  `json:"extract_usage"`
				} `json:"key"`
				Account struct {
					CurrentPlan   string `json:"current_plan"`
					PlanUsage     int    `json:"plan_usage"`
					PlanLimit     *int   `json:"plan_limit"`
					PlanRemaining *int   `json:"plan_remaining"`
				} `json:"account"`
			} `json:"result"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || len(res.Results) == 0 {
		return "- respons tidak dikenali: " + clip(out, 200) + "\n"
	}
	r := res.Results[0]
	switch {
	case r.Error == "NOT_CONNECTED":
		return "- belum terhubung: isi API key Tavily di portal workbench\n"
	case r.Error != "":
		return "- gagal dibaca: " + clip(r.Error, 200) + "\n"
	}
	k, a := r.Result.Key, r.Result.Account
	var b strings.Builder
	if k.Limit != nil && k.Remaining != nil {
		fmt.Fprintf(&b, "- menurut API, key: %d / %d terpakai, sisa %d (search %d, extract %d)\n",
			k.Usage, *k.Limit, *k.Remaining, k.SearchUsage, k.ExtractUsage)
	} else {
		fmt.Fprintf(&b, "- menurut API, key: %d terpakai, tanpa batas per key (search %d, extract %d)\n",
			k.Usage, k.SearchUsage, k.ExtractUsage)
	}
	if a.PlanLimit != nil && a.PlanRemaining != nil {
		fmt.Fprintf(&b, "- menurut API, paket %s: %d / %d terpakai, sisa %d\n", a.CurrentPlan, a.PlanUsage, *a.PlanLimit, *a.PlanRemaining)
	}
	return b.String()
}

func tokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

// sendPhotos sends the answer's photos before the text reply. A photo
// Telegram cannot fetch is noted in the reply instead of failing it.
func sendPhotos(ctx context.Context, tg *Telegram, chatID int64, box *photoBox, answer string) string {
	if tg == nil {
		return answer
	}
	failed := 0
	for _, p := range box.photos {
		if err := tg.SendPhoto(ctx, chatID, p.URL, p.Caption); err != nil {
			slog.Warn("sendPhoto", "url", p.URL, "err", err)
			failed++
		}
	}
	if failed > 0 {
		answer += fmt.Sprintf("\n\n(%d foto gagal dimuat oleh Telegram)", failed)
	}
	return answer
}

func clip(s string, n int) string {
	if r := []rune(strings.TrimSpace(s)); len(r) > n {
		return string(r[:n]) + "..."
	}
	return strings.TrimSpace(s)
}

// keepTyping refreshes the "typing..." status every 4 seconds (Telegram
// shows it for at most 5) until the returned stop function is called.
func keepTyping(ctx context.Context, tg *Telegram, chatID int64) (stop func()) {
	if tg == nil { // tests
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if err := tg.SendTyping(ctx, chatID); err != nil && ctx.Err() == nil {
				slog.Warn("sendChatAction", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(4 * time.Second):
			}
		}
	}()
	return func() { cancel(); <-done }
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
