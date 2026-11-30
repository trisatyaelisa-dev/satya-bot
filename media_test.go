package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestIdleStartsNewConversation(t *testing.T) {
	llm := &fakeLLM{responses: []string{
		message("end_turn", `[{"type":"text","text":"satu"}]`),
		message("end_turn", `[{"type":"text","text":"dua"}]`),
	}}
	chat := newTestChat(t, llm)
	chat.idle = time.Hour
	ctx := context.Background()

	if _, err := chat.Reply(ctx, 42, "a"); err != nil {
		t.Fatal(err)
	}
	// Age the saved messages past the idle limit.
	old := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	if _, err := chat.store.db.Exec(`UPDATE messages SET created_at = ?`, old); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.Reply(ctx, 42, "b"); err != nil {
		t.Fatal(err)
	}
	if n := len(llm.requests[1]["messages"].([]any)); n != 1 {
		t.Fatalf("after idle sent %d messages, want 1", n)
	}
}

func TestUsageIsRecorded(t *testing.T) {
	llm := &fakeLLM{responses: []string{
		message("tool_use", `[{"type":"tool_use","id":"tu_1","name":"get_vps_status","input":{}}]`),
		message("end_turn", `[{"type":"text","text":"ok"}]`),
	}}
	chat := newTestChat(t, llm)
	ctx := context.Background()
	if _, err := chat.Reply(ctx, 42, "vps?"); err != nil {
		t.Fatal(err)
	}
	u, err := chat.store.UsageSince(ctx, time.Now().Add(-time.Minute))
	if err != nil || u.Requests != 2 || u.Input != 20 || u.Output != 10 {
		t.Fatalf("usage = %+v, %v; want 2 requests, 20 in, 10 out", u, err)
	}
	report := usageReport(ctx, chat)
	if !strings.Contains(report, "token hari ini: 2 request") {
		t.Fatalf("report: %q", report)
	}
}

// fakeTelegram serves getFile and the file download for one file.
func fakeTelegram(t *testing.T, content []byte) *Telegram {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/botTEST/getFile":
			io.WriteString(w, `{"ok":true,"result":{"file_path":"photos/f.jpg","file_size":`+jsonInt(len(content))+`}}`)
		case "/file/botTEST/photos/f.jpg":
			w.Write(content)
		case "/botTEST/sendChatAction":
			io.WriteString(w, `{"ok":true,"result":true}`)
		case "/botTEST/sendPhoto":
			body, _ := io.ReadAll(r.Body)
			sentPhotos = append(sentPhotos, string(body))
			io.WriteString(w, `{"ok":true,"result":{}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return &Telegram{baseURL: srv.URL + "/botTEST", http: srv.Client()}
}

var sentPhotos []string

func jsonInt(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestPhotoGoesToClaudeWithCaption(t *testing.T) {
	llm := &fakeLLM{responses: []string{message("end_turn", `[{"type":"text","text":"Itu kucing."}]`)}}
	chat := newTestChat(t, llm)
	tg := fakeTelegram(t, []byte("JPEGDATA"))
	msg := &Message{Caption: "/ask hewan apa ini?", Photo: []PhotoSize{{FileID: "small"}, {FileID: "big"}}}

	if got := handle(context.Background(), tg, config{chatID: 7}, chat, msg); got != "Itu kucing." {
		t.Fatalf("reply = %q", got)
	}
	sent, _ := json.Marshal(llm.requests[0]["messages"])
	for _, want := range []string{`"type":"image"`, `"media_type":"image/jpeg"`, `"data":"SlBFR0RBVEE="`, `"text":"hewan apa ini?"`} {
		if !strings.Contains(string(sent), want) {
			t.Errorf("request missing %s: %s", want, sent)
		}
	}
}

func TestPDFAndUnsupportedFiles(t *testing.T) {
	llm := &fakeLLM{responses: []string{message("end_turn", `[{"type":"text","text":"Ringkasan."}]`)}}
	chat := newTestChat(t, llm)
	tg := fakeTelegram(t, []byte("%PDF-1.7"))
	ctx := context.Background()

	pdf := &Message{Document: &Document{FileID: "d", MimeType: "application/pdf", FileSize: 8}}
	if got := handle(ctx, tg, config{chatID: 7}, chat, pdf); got != "Ringkasan." {
		t.Fatalf("pdf reply = %q", got)
	}
	sent, _ := json.Marshal(llm.requests[0]["messages"])
	if !strings.Contains(string(sent), `"type":"document"`) || !strings.Contains(string(sent), `"text":"Ringkas dokumen ini."`) {
		t.Errorf("pdf request: %s", sent)
	}

	zip := &Message{Document: &Document{FileID: "z", MimeType: "application/zip"}}
	if got := handle(ctx, tg, config{chatID: 7}, chat, zip); !strings.Contains(got, "belum didukung") {
		t.Errorf("zip reply = %q", got)
	}
	big := &Message{Document: &Document{FileID: "b", MimeType: "application/pdf", FileSize: 50 << 20}}
	if got := handle(ctx, tg, config{chatID: 7}, chat, big); !strings.Contains(got, "terlalu besar") {
		t.Errorf("big reply = %q", got)
	}
	if len(llm.requests) != 1 {
		t.Errorf("unsupported files reached the model: %d requests", len(llm.requests))
	}
}

func TestResearchModeAsksForMoreEffort(t *testing.T) {
	llm := &fakeLLM{responses: []string{message("end_turn", `[{"type":"text","text":"hasil riset"}]`)}}
	chat := newTestChat(t, llm)
	if got := handle(context.Background(), nil, config{chatID: 7}, chat, &Message{Text: "/riset harga emas"}); got != "hasil riset" {
		t.Fatalf("reply = %q", got)
	}
	req := llm.requests[0]
	effort := req["output_config"].(map[string]any)["effort"]
	system, _ := json.Marshal(req["system"])
	if effort != "high" || !strings.Contains(string(system), "MODE RISET") {
		t.Fatalf("effort=%v, research prompt present=%v", effort, strings.Contains(string(system), "MODE RISET"))
	}
}

func TestSendPhotoGoesOutBeforeTheAnswer(t *testing.T) {
	sentPhotos = nil
	llm := &fakeLLM{responses: []string{
		message("tool_use", `[{"type":"tool_use","id":"tu_1","name":"send_photo","input":{"url":"https://example.com/a.jpg","caption":"Foto (sumber: example.com)"}},`+
			`{"type":"tool_use","id":"tu_2","name":"send_photo","input":{"url":"file:///etc/passwd"}}]`),
		message("end_turn", `[{"type":"text","text":"Ini fotonya."}]`),
	}}
	chat := newTestChat(t, llm)
	tg := fakeTelegram(t, nil)
	got := handle(context.Background(), tg, config{chatID: 7}, chat, &Message{Text: "/ask foto tokoh x"})
	if got != "Ini fotonya." {
		t.Fatalf("reply = %q", got)
	}
	if len(sentPhotos) != 1 || !strings.Contains(sentPhotos[0], "https://example.com/a.jpg") {
		t.Fatalf("sent photos = %v; want only the https one", sentPhotos)
	}
	second, _ := json.Marshal(llm.requests[1]["messages"])
	if !strings.Contains(string(second), "URL gambar tidak valid") {
		t.Errorf("model was not told the file:// URL was rejected: %s", second)
	}
}
