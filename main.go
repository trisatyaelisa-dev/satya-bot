// satya-bot sends VPS status notifications to one Telegram chat.
//
// Two loops run side by side:
//   - watch reads status.json every CHECK_INTERVAL and messages the chat when
//     a service goes down or recovers, or when status.json stops updating.
//   - poll long-polls Telegram for commands (/status) from that same chat.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type config struct {
	token         string
	chatID        int64
	statusFile    string
	checkInterval time.Duration
	staleAfter    time.Duration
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
	slog.Info("started", "bot", name, "chat_id", cfg.chatID, "status_file", cfg.statusFile)

	var wg sync.WaitGroup
	wg.Go(func() { watch(ctx, tg, cfg) })
	wg.Go(func() { poll(ctx, tg, cfg) })
	wg.Wait()
	slog.Info("stopped")
}

func loadConfig() (config, error) {
	cfg := config{
		token:         os.Getenv("TELEGRAM_BOT_TOKEN"),
		statusFile:    envOr("STATUS_FILE", "/status/status.json"),
		checkInterval: time.Minute,
		staleAfter:    3 * time.Minute,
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
		"CHECK_INTERVAL": &cfg.checkInterval,
		"STALE_AFTER":    &cfg.staleAfter,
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

func poll(ctx context.Context, tg *Telegram, cfg config) {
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
			if err := tg.SendMessage(ctx, cfg.chatID, reply(cfg, u.Message.Text)); err != nil {
				slog.Error("send reply", "err", err)
			}
		}
	}
}

func reply(cfg config, text string) string {
	// In groups a command can arrive as "/status@satya_bot". Stickers and
	// photos arrive with empty text.
	first, _, _ := strings.Cut(strings.TrimSpace(text), " ")
	cmd, _, _ := strings.Cut(first, "@")
	switch cmd {
	case "/status":
		s, err := ReadStatus(cfg.statusFile)
		if err != nil {
			return "status.json tidak bisa dibaca: " + err.Error()
		}
		return Summary(s, time.Now())
	default:
		return "Perintah: /status"
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
