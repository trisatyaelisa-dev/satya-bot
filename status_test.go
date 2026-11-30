package main

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func status(svcs map[string]bool) Status {
	s := Status{UpdatedAt: time.Now(), Services: map[string]Service{}}
	for name, ok := range svcs {
		s.Services[name] = Service{OK: ok, MS: 1}
	}
	return s
}

func TestChanges(t *testing.T) {
	tests := []struct {
		name      string
		prev, cur Status
		want      []string
	}{
		{"first read, all up", Status{}, status(map[string]bool{"a": true}), nil},
		{"first read, one down", Status{}, status(map[string]bool{"a": true, "b": false}), []string{"DOWN b"}},
		{"no change", status(map[string]bool{"a": false}), status(map[string]bool{"a": false}), nil},
		{"goes down", status(map[string]bool{"a": true}), status(map[string]bool{"a": false}), []string{"DOWN a"}},
		{"recovers", status(map[string]bool{"a": false}), status(map[string]bool{"a": true}), []string{"UP a (pulih)"}},
		{"removed", status(map[string]bool{"a": true}), status(nil), []string{"GONE a (tidak ada lagi di status.json)"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Changes(tt.prev, tt.cur); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Changes() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCheckRetriesFailedSend(t *testing.T) {
	cfg := config{statusFile: "testdata/missing.json", staleAfter: time.Hour}
	var last Status
	unavailable := false
	sent := 0
	failing := func(string) bool { sent++; return false }

	check(cfg, &last, &unavailable, failing)
	check(cfg, &last, &unavailable, failing)
	if sent != 2 || unavailable {
		t.Fatalf("failed send must be retried: sent=%d unavailable=%v", sent, unavailable)
	}

	ok := func(string) bool { sent++; return true }
	check(cfg, &last, &unavailable, ok)
	check(cfg, &last, &unavailable, ok)
	if sent != 3 || !unavailable {
		t.Fatalf("reported problem must not repeat: sent=%d unavailable=%v", sent, unavailable)
	}
}

func TestStaleStatus(t *testing.T) {
	// testdata/status.json is dated 2026-11-30, older than one minute.
	cfg := config{statusFile: "testdata/status.json", staleAfter: time.Minute}
	var last Status
	unavailable := false
	var msg string
	check(cfg, &last, &unavailable, func(s string) bool { msg = s; return true })
	if !strings.Contains(msg, "tidak update sejak 2026-11-30T03:48:01Z") {
		t.Fatalf("got %q", msg)
	}
}

func TestHandleCommands(t *testing.T) {
	cfg := config{statusFile: "testdata/status.json"}
	ctx := context.Background()
	noChat := "Chat belum aktif: OPENCODE_API_KEY belum diisi.\n\n" + helpText
	cases := map[string]string{
		"":           "Saya hanya bisa membaca pesan teks.",
		"   ":        "Saya hanya bisa membaca pesan teks.",
		"/start":     helpText,
		"/help":      helpText,
		"halo":       "Untuk bertanya ke Claude, awali dengan /ask, misalnya:\n/ask halo\n\n" + helpText,
		"/ask halo":  noChat,
		"/reset":     noChat,
		"/unknown x": "Untuk bertanya ke Claude, awali dengan /ask, misalnya:\n/ask /unknown x\n\n" + helpText,
	}
	for text, want := range cases {
		if got := handle(ctx, nil, cfg, nil, &Message{Text: text}); got != want {
			t.Errorf("handle(%q) = %q, want %q", text, got, want)
		}
	}
	for _, text := range []string{"/status", "/status@satya_bot", " /status now"} {
		if got := handle(ctx, nil, cfg, nil, &Message{Text: text}); !strings.Contains(got, "UP   grafana 1ms") {
			t.Errorf("handle(%q) = %q", text, got)
		}
	}
}

func TestHandleAskNeedsQuestion(t *testing.T) {
	chat := newTestChat(t, &fakeLLM{})
	for _, text := range []string{"/ask", "/ask   ", "/ask@SattyaBot"} {
		got := handle(context.Background(), nil, config{}, chat, &Message{Text: text})
		if !strings.HasPrefix(got, "Tulis pertanyaannya setelah /ask") {
			t.Errorf("handle(%q) = %q", text, got)
		}
	}
}

func TestHandleAskSendsOnlyTheQuestion(t *testing.T) {
	llm := &fakeLLM{responses: []string{message("end_turn", `[{"type":"text","text":"ok"}]`)}}
	chat := newTestChat(t, llm)
	if got := handle(context.Background(), nil, config{chatID: 7}, chat, &Message{Text: "/ask@SattyaBot  halo dunia "}); got != "ok" {
		t.Fatalf("reply = %q", got)
	}
	msgs, _ := json.Marshal(llm.requests[0]["messages"])
	if !strings.Contains(string(msgs), `"text":"halo dunia"`) {
		t.Fatalf("model got %s", msgs)
	}
}
