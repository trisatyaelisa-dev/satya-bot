package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"
)

// fakeLLM answers /v1/messages with the queued responses in order and records
// each request body and the headers the bot is expected to send.
type fakeLLM struct {
	mu        sync.Mutex
	responses []string
	requests  []map[string]any
	sessions  []string
	agents    []string
}

func (f *fakeLLM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path != "/v1/messages" {
		http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var req map[string]any
	_ = json.Unmarshal(body, &req)
	f.requests = append(f.requests, req)
	f.sessions = append(f.sessions, r.Header.Get("x-opencode-session"))
	f.agents = append(f.agents, r.Header.Get("User-Agent"))
	if len(f.responses) == 0 {
		http.Error(w, `{"type":"error","error":{"type":"api_error","message":"no more responses"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, f.responses[0])
	f.responses = f.responses[1:]
}

func message(stop string, content string) string {
	return `{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5",` +
		`"content":` + content + `,"stop_reason":"` + stop + `","stop_sequence":null,` +
		`"usage":{"input_tokens":10,"output_tokens":5}}`
}

func newTestChat(t *testing.T, llm *fakeLLM) *Chat {
	t.Helper()
	srv := httptest.NewServer(llm)
	t.Cleanup(srv.Close)
	store, err := OpenStore(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return NewChat(config{
		llmBaseURL: srv.URL,
		llmKey:     "test-key",
		llmModel:   "claude-haiku-5-5",
		statusFile: "testdata/status.json",
	}, store)
}

func TestReplyRunsToolAndKeepsHistory(t *testing.T) {
	llm := &fakeLLM{responses: []string{
		message("tool_use", `[{"type":"tool_use","id":"tu_1","name":"get_vps_status","input":{}}]`),
		message("end_turn", `[{"type":"text","text":"Semua service UP."}]`),
		message("end_turn", `[{"type":"text","text":"Sama-sama."}]`),
	}}
	chat := newTestChat(t, llm)
	ctx := context.Background()

	got, err := chat.Reply(ctx, 42, "vps aman?")
	if err != nil || got != "Semua service UP." {
		t.Fatalf("Reply = %q, %v", got, err)
	}

	// Second request carries the tool result (get_vps_status now lives in workbench,
	// so locally it is an unknown tool, which still exercises the round trip).
	second, _ := json.Marshal(llm.requests[1]["messages"])
	if !strings.Contains(string(second), `"tool_use_id":"tu_1"`) || !strings.Contains(string(second), `unknown tool: get_vps_status`) {
		t.Fatalf("tool result missing from second request: %s", second)
	}

	// A follow-up sends the whole saved exchange first: user, assistant
	// tool_use, user tool_result, assistant answer, then the new message.
	if _, err := chat.Reply(ctx, 42, "makasih"); err != nil {
		t.Fatal(err)
	}
	if n := len(llm.requests[2]["messages"].([]any)); n != 5 {
		t.Fatalf("follow-up sent %d messages, want 5", n)
	}

	for i := range llm.requests {
		if llm.sessions[i] == "" || llm.sessions[i] != llm.sessions[0] {
			t.Errorf("request %d x-opencode-session = %q, want stable non-empty", i, llm.sessions[i])
		}
		if llm.agents[i] != userAgent {
			t.Errorf("request %d User-Agent = %q", i, llm.agents[i])
		}
	}
}

func TestResetStartsEmptyConversation(t *testing.T) {
	llm := &fakeLLM{responses: []string{
		message("end_turn", `[{"type":"text","text":"satu"}]`),
		message("end_turn", `[{"type":"text","text":"dua"}]`),
	}}
	chat := newTestChat(t, llm)
	ctx := context.Background()

	if _, err := chat.Reply(ctx, 42, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.store.Reset(ctx, 42); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.Reply(ctx, 42, "b"); err != nil {
		t.Fatal(err)
	}
	if n := len(llm.requests[1]["messages"].([]any)); n != 1 {
		t.Fatalf("after reset sent %d messages, want 1", n)
	}
	if llm.sessions[0] == llm.sessions[1] {
		t.Errorf("new conversation reused session id %q", llm.sessions[0])
	}
}

func TestFailedRequestSavesNothing(t *testing.T) {
	llm := &fakeLLM{responses: []string{
		message("tool_use", `[{"type":"tool_use","id":"tu_1","name":"get_vps_status","input":{}}]`),
		// second call gets a 500: the turn must not be half saved
	}}
	chat := newTestChat(t, llm)
	ctx := context.Background()

	if _, err := chat.Reply(ctx, 42, "vps?"); err == nil {
		t.Fatal("expected an error")
	}
	_, history, err := chat.store.Conversation(ctx, 42, 0)
	if err != nil || len(history) != 0 {
		t.Fatalf("history after failure = %d messages, %v; want 0", len(history), err)
	}
}

func TestSplitMessage(t *testing.T) {
	if got := splitMessage("halo", 4096); len(got) != 1 || got[0] != "halo" {
		t.Fatalf("short text: %q", got)
	}

	long := strings.Repeat("baris pendek\n", 1000) // 13000 chars
	parts := splitMessage(long, 4096)
	if len(parts) != 4 {
		t.Fatalf("got %d parts", len(parts))
	}
	for _, p := range parts {
		if utf16Len(p) > 4096 || strings.HasSuffix(p, "\n") {
			t.Fatalf("bad part: len %d", utf16Len(p))
		}
	}

	// Emoji count as two UTF-16 units each.
	emoji := strings.Repeat("😀", 3000)
	for _, p := range splitMessage(emoji, 4096) {
		if n := len(utf16.Encode([]rune(p))); n > 4096 {
			t.Fatalf("emoji part has %d UTF-16 units", n)
		}
	}
}

// TestLiveOpenCode calls the real endpoint. It runs only when
// LIVE_OPENCODE_API_KEY is set, and costs a few small requests.
func TestLiveOpenCode(t *testing.T) {
	key := os.Getenv("LIVE_OPENCODE_API_KEY")
	if key == "" {
		t.Skip("LIVE_OPENCODE_API_KEY not set")
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	chat := NewChat(config{
		llmBaseURL: "https://opencode.ai/inference/go/anthropic",
		llmKey:     key,
		llmModel:   "claude-haiku-5-5",
	}, store)
	if wbKey := os.Getenv("LIVE_WB_KEY"); wbKey != "" {
		wb := NewWorkbench("https://mcp.trisatya.dev/mcp", wbKey)
		if err := wb.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer wb.Close()
		chat.UseWorkbench(wb)
	}
	ctx := context.Background()
	for _, q := range []string{
		"Bagaimana kondisi VPS sekarang? Satu kalimat.",
		"Berapa rupiah untuk 250 SGD hari ini?",
		"Saya menabung Rp1.500.000 per bulan, bunga 5% per tahun dihitung bulanan, selama 5 tahun. Saldo akhirnya?",
		"Penjualan 5 bulan: 120, 135, 150, 170, 190. Prediksi 3 bulan ke depan, singkat.",
	} {
		answer, err := chat.Reply(ctx, 1, q)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("Q: %s\nA: %s", q, answer)
	}
	u, _ := chat.store.UsageSince(ctx, time.Now().Add(-time.Hour))
	t.Logf("usage: %+v", u)
}

func TestWikipediaTools(t *testing.T) {
	var agent string
	wiki := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agent = r.Header.Get("User-Agent")
		switch r.URL.Path {
		case "/w/rest.php/v1/search/page":
			io.WriteString(w, `{"pages":[{"key":"Presiden_Indonesia","title":"Presiden Indonesia",`+
				`"description":"Kepala negara","excerpt":"<span class=\"searchmatch\">Presiden</span> Republik &amp; ..."}]}`)
		case "/w/api.php":
			if r.URL.Query().Get("titles") == "Tidak_ada" {
				io.WriteString(w, `{"query":{"pages":[{"title":"Tidak ada","missing":true}]}}`)
				return
			}
			io.WriteString(w, `{"query":{"pages":[{"title":"Presiden Indonesia",`+
				`"fullurl":"https://id.wikipedia.org/wiki/Presiden_Indonesia","extract":"`+strings.Repeat("a", 13000)+`"}]}}`)
		}
	}))
	defer wiki.Close()
	c := &Chat{wikiURL: wiki.URL, http: wiki.Client()}
	ctx := context.Background()

	out, isErr := c.runTool(ctx, "wikipedia_search", []byte(`{"query":"presiden"}`))
	if isErr || !strings.Contains(out, "judul: Presiden_Indonesia") || !strings.Contains(out, "Presiden Republik & ...") {
		t.Fatalf("search: %q isErr=%v", out, isErr)
	}
	if agent != wikiUserAgent {
		t.Errorf("User-Agent = %q", agent)
	}

	out, isErr = c.runTool(ctx, "wikipedia_article", []byte(`{"title":"Presiden_Indonesia"}`))
	if isErr || !strings.HasSuffix(out, "[...dipotong]") || !strings.Contains(out, "https://id.wikipedia.org/wiki/Presiden_Indonesia") {
		t.Fatalf("article: isErr=%v, tail %q", isErr, out[len(out)-30:])
	}

	if _, isErr := c.runTool(ctx, "wikipedia_article", []byte(`{"title":"Tidak_ada"}`)); !isErr {
		t.Error("missing article should be an error")
	}
}
