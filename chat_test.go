package main

import (
	"context"
	"encoding/base64"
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

	"github.com/anthropics/anthropic-sdk-go/v2"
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

	// Second request carries the tool result with the real status.json.
	second, _ := json.Marshal(llm.requests[1]["messages"])
	if !strings.Contains(string(second), `"tool_use_id":"tu_1"`) || !strings.Contains(string(second), `uptime_s`) {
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
// LIVE_OPENCODE_API_KEY is set, and costs one small request.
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
	cfg, _ := loadConfig() // only for the LLM defaults
	chat := NewChat(config{
		llmBaseURL: cfg.llmBaseURL,
		llmKey:     key,
		llmModel:   cfg.llmModel,
		statusFile: "testdata/status.json",
	}, store)

	ctx := context.Background()
	answer, err := chat.Reply(ctx, 1, "Service apa saja yang jalan di VPS dan berapa persen memorinya? Satu kalimat.")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("answer: %s", answer)
	_, history, _ := chat.store.Conversation(ctx, 1, 0)
	t.Logf("saved %d messages (4 means the tool was used)", len(history))
	if !strings.Contains(answer, "48") {
		t.Errorf("answer does not mention mem_used_pct 48 from testdata")
	}

	answer, err = chat.Reply(ctx, 1, "berapa harga dollar saat ini jika dirupiahkan")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("answer: %s", answer)

	answer, err = chat.Reply(ctx, 1, "siapa presiden indonesia sekarang dan sejak kapan?")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("answer: %s", answer)

	for _, q := range []string{
		"berikan harga perbandingan biznet dan sumopod",
		"jelaskan singkat bedanya TCP dan UDP",
	} {
		answer, err = chat.Reply(ctx, 1, q)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("Q: %s\nanswer: %s", q, answer)
	}

	if path := os.Getenv("LIVE_IMAGE"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		answer, err = chat.ReplyBlocks(ctx, 1, normal,
			anthropic.NewImageBlockBase64("image/jpeg", base64.StdEncoding.EncodeToString(data)),
			anthropic.NewTextBlock("Apa isi gambar ini? Dua kalimat."))
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("image answer: %s", answer)
	}
	u, _ := chat.store.UsageSince(ctx, time.Now().Add(-time.Hour))
	t.Logf("usage: %+v", u)
	if q, err := chat.GoQuota(ctx); err == nil {
		t.Logf("%s", q)
	} else {
		t.Errorf("GoQuota: %v", err)
	}
}

func TestExchangeRateTool(t *testing.T) {
	var gotQuery string
	rates := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		io.WriteString(w, `{"amount":1.0,"base":"USD","date":"2026-11-27","rates":{"IDR":18378}}`)
	}))
	defer rates.Close()
	c := &Chat{ratesURL: rates.URL, http: rates.Client()}
	ctx := context.Background()

	out, isErr := c.runTool(ctx, "get_exchange_rate", []byte(`{"from":"usd","to":" idr "}`))
	if isErr || !strings.Contains(out, `"IDR":18378`) || !strings.Contains(out, "ECB") {
		t.Fatalf("got %q, isErr=%v", out, isErr)
	}
	if gotQuery != "amount=1&from=USD&to=IDR" {
		t.Errorf("query = %q", gotQuery)
	}

	for _, bad := range []string{`{"from":"USD","to":"IDR&x=1"}`, `{"from":"../","to":"IDR"}`, `not json`} {
		if _, isErr := c.runTool(ctx, "get_exchange_rate", []byte(bad)); !isErr {
			t.Errorf("input %s should be rejected", bad)
		}
	}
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

func TestWebSearchTool(t *testing.T) {
	var auth string
	var body map[string]any
	status := http.StatusOK
	tavily := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(status)
		io.WriteString(w, `{"results":[{"title":"Kurs hari ini","url":"https://example.com/kurs",`+
			`"content":"USD 18.400","published_date":"Mon, 30 Nov 2026 01:00:00 GMT"}]}`)
	}))
	defer tavily.Close()
	c := &Chat{tavilyURL: tavily.URL, tavilyKey: "tvly-test", http: tavily.Client()}
	ctx := context.Background()

	out, isErr := c.runTool(ctx, "web_search", []byte(`{"query":"kurs","topic":"news","time_range":"bogus"}`))
	if isErr || !strings.Contains(out, "https://example.com/kurs") || !strings.Contains(out, "terbit: Mon, 30 Nov") {
		t.Fatalf("got %q isErr=%v", out, isErr)
	}
	if auth != "Bearer tvly-test" || body["topic"] != "news" || body["search_depth"] != "basic" {
		t.Errorf("auth=%q body=%v", auth, body)
	}
	if _, ok := body["time_range"]; ok {
		t.Error("invalid time_range must not be forwarded")
	}

	status = 432
	if out, isErr := c.runTool(ctx, "web_search", []byte(`{"query":"x"}`)); !isErr || !strings.Contains(out, "kuota") {
		t.Errorf("432: %q", out)
	}

	noKey := NewChat(config{}, nil)
	for _, tool := range noKey.tools {
		if tool.OfTool.Name == "web_search" {
			t.Error("web_search offered without TAVILY_API_KEY")
		}
	}
	if _, isErr := noKey.runTool(ctx, "web_search", []byte(`{"query":"x"}`)); !isErr {
		t.Error("web_search ran without a key")
	}
}

func TestWebFetchTool(t *testing.T) {
	var body map[string]any
	tavily := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/extract" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["urls"].([]any)[0] == "https://gagal.example/" {
			io.WriteString(w, `{"results":[],"failed_results":[{"url":"https://gagal.example/","error":"Failed to retrieve content"}]}`)
			return
		}
		io.WriteString(w, `{"results":[{"url":"https://sumopod.com/pricing","raw_content":"VPS 1 GB Rp50.000"}],"failed_results":[]}`)
	}))
	defer tavily.Close()
	c := &Chat{tavilyURL: tavily.URL, tavilyKey: "tvly-test", http: tavily.Client()}
	ctx := context.Background()

	out, isErr := c.runTool(ctx, "web_fetch", []byte(`{"url":"https://sumopod.com/pricing","query":"harga VPS"}`))
	if isErr || !strings.Contains(out, "Rp50.000") || body["query"] != "harga VPS" || body["format"] != "text" {
		t.Fatalf("got %q isErr=%v body=%v", out, isErr, body)
	}
	if out, isErr := c.runTool(ctx, "web_fetch", []byte(`{"url":"https://gagal.example/"}`)); !isErr || !strings.Contains(out, "Failed to retrieve") {
		t.Errorf("failed page: %q", out)
	}
	for _, bad := range []string{`{"url":"file:///etc/passwd"}`, `{"url":"localhost:3000"}`, `{"url":""}`} {
		if _, isErr := c.runTool(ctx, "web_fetch", []byte(bad)); !isErr {
			t.Errorf("%s should be rejected", bad)
		}
	}
}
