package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeWorkbench is an MCP server with workbench's meta-tool shapes.
type fakeWorkbench struct {
	mu       sync.Mutex
	executed []string
	keys     []string
}

func (f *fakeWorkbench) handler() http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "fake-workbench", Version: "1"}, nil)
	schema := map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}}
	text := func(s string) *mcp.CallToolResult {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
	}
	srv.AddTool(&mcp.Tool{Name: "search_tools", Description: "Search tools", InputSchema: schema},
		func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var a struct {
				Query any `json:"query"`
			}
			_ = json.Unmarshal(r.Params.Arguments, &a)
			if _, ok := a.Query.(string); !ok {
				return nil, &jsonrpc.Error{Code: -32602, Message: "Invalid arguments: query must be a string"}
			}
			return text(`{"tools":[{"name":"browser_read_text","effect":"read"}]}`), nil
		})
	srv.AddTool(&mcp.Tool{Name: "get_tool_schema", Description: "Get schema", InputSchema: schema},
		func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var a struct{ Tool string }
			_ = json.Unmarshal(r.Params.Arguments, &a)
			effect := map[string]string{
				"browser_read_text": "read", "browser_navigate": "write",
				"browser_click": "write", "gmail_send_email": "destructive",
				"tavily_usage": "read",
			}[a.Tool]
			if effect == "" {
				return text(`{"error":"Tool not found"}`), nil
			}
			return text(`{"schema":{},"effect":"` + effect + `"}`), nil
		})
	srv.AddTool(&mcp.Tool{Name: "execute_tools", Description: "Execute", InputSchema: map[string]any{"type": "object"}},
		func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var a struct {
				Executions []struct{ Tool string } `json:"executions"`
			}
			_ = json.Unmarshal(r.Params.Arguments, &a)
			f.mu.Lock()
			for _, e := range a.Executions {
				f.executed = append(f.executed, e.Tool)
			}
			f.mu.Unlock()
			if len(a.Executions) == 1 && a.Executions[0].Tool == "tavily_usage" {
				return text(`{"results":[{"result":{"key":{"usage":15,"limit":1000,"remaining":985,"search_usage":10,"extract_usage":5},` +
					`"account":{"current_plan":"Researcher","plan_usage":15,"plan_limit":1000,"plan_remaining":985}}}]}`), nil
			}
			return text(`{"results":[{"result":"isi halaman"}]}`), nil
		})
	srv.AddTool(&mcp.Tool{Name: "curl_session", Description: "Raw request", InputSchema: map[string]any{"type": "object"}},
		func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return text("should not be reachable"), nil
		})

	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.keys = append(f.keys, r.Header.Get("x-workbench-api-key"))
		f.mu.Unlock()
		h.ServeHTTP(w, r)
	})
}

func startFakeWorkbench(t *testing.T) (*fakeWorkbench, *Workbench) {
	t.Helper()
	f := &fakeWorkbench{}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	wb := NewWorkbench(srv.URL, "wb-test-key")
	if err := wb.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(wb.Close) // runs before srv.Close
	return f, wb
}

func TestWorkbenchToolsAndPolicy(t *testing.T) {
	f, wb := startFakeWorkbench(t)
	ctx := context.Background()

	var names []string
	for _, tool := range wb.Tools() {
		names = append(names, tool.OfTool.Name)
	}
	if strings.Join(names, ",") != "wb_execute_tools,wb_get_tool_schema,wb_search_tools" {
		t.Fatalf("offered tools = %v (curl_session must not be offered)", names)
	}

	out, isErr := wb.Run(ctx, "wb_search_tools", []byte(`{"query":"read web page"}`))
	if isErr || !strings.Contains(out, "browser_read_text") {
		t.Fatalf("search: %q %v", out, isErr)
	}

	allowed := `{"executions":[{"tool":"browser_navigate","args":{"url":"https://example.com"}},{"tool":"browser_read_text"}]}`
	if out, isErr := wb.Run(ctx, "wb_execute_tools", []byte(allowed)); isErr || !strings.Contains(out, "isi halaman") {
		t.Fatalf("allowed execute: %q %v", out, isErr)
	}

	for _, bad := range []string{
		`{"executions":[{"tool":"gmail_send_email","args":{}}]}`,
		`{"executions":[{"tool":"browser_read_text"},{"tool":"browser_click"}]}`,
		`{"executions":[{"tool":"no_such_tool"}]}`,
		`{"executions":[]}`,
	} {
		if out, isErr := wb.Run(ctx, "wb_execute_tools", []byte(bad)); !isErr || !strings.Contains(out, "Ditolak") {
			t.Errorf("%s: should be refused, got %q", bad, out)
		}
	}
	// A server-side argument error comes back as a tool error, not a reconnect.
	if out, isErr := wb.Run(ctx, "wb_search_tools", []byte(`{"query":123}`)); !isErr || out == "" {
		t.Errorf("bad args: %q %v", out, isErr)
	}
	if out, isErr := wb.Run(ctx, "wb_curl_session", []byte(`{}`)); !isErr || strings.Contains(out, "reachable") {
		t.Errorf("curl_session ran: %q", out)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Join(f.executed, ",") != "browser_navigate,browser_read_text" {
		t.Errorf("executed on server = %v; refused calls must never reach execute_tools", f.executed)
	}
	for _, k := range f.keys {
		if k != "wb-test-key" {
			t.Fatalf("request without API key header: %q", k)
		}
	}
}

func TestChatUsesWorkbenchTools(t *testing.T) {
	_, wb := startFakeWorkbench(t)
	llm := &fakeLLM{responses: []string{
		message("tool_use", `[{"type":"tool_use","id":"tu_1","name":"wb_search_tools","input":{"query":"browser"}}]`),
		message("end_turn", `[{"type":"text","text":"ketemu"}]`),
	}}
	chat := newTestChat(t, llm)
	chat.UseWorkbench(wb)
	if got, err := chat.Reply(context.Background(), 1, "cari tool"); err != nil || got != "ketemu" {
		t.Fatalf("reply %q %v", got, err)
	}
	sent, _ := json.Marshal(llm.requests[1]["messages"])
	if !strings.Contains(string(sent), "browser_read_text") {
		t.Fatalf("tool result not sent back: %s", sent)
	}
	tools, _ := json.Marshal(llm.requests[0]["tools"])
	if !strings.Contains(string(tools), `"wb_execute_tools"`) {
		t.Fatalf("workbench tools not offered: %s", tools)
	}
}

func TestUsageReportShowsTavily(t *testing.T) {
	_, wb := startFakeWorkbench(t)
	chat := newTestChat(t, &fakeLLM{})
	chat.UseWorkbench(wb)
	report := usageReport(context.Background(), chat)
	for _, want := range []string{
		"menurut API, key: 15 / 1000 terpakai, sisa 985 (search 10, extract 5)",
		"menurut API, paket Researcher: 15 / 1000 terpakai, sisa 985",
		"Workbench (WORKBENCH_API_KEY)\n- terhubung",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("missing %q in:\n%s", want, report)
		}
	}
}

func TestTavilyCreditsAreCounted(t *testing.T) {
	chat := newTestChat(t, &fakeLLM{})
	ctx := context.Background()
	in := []byte(`{"executions":[{"tool":"tavily_search","args":{"query":"a","depth":"advanced"}},` +
		`{"tool":"tavily_search","args":{"query":"b"}},{"tool":"tavily_extract","args":{"url":"https://example.com"}},` +
		`{"tool":"tavily_search","args":{"query":"c"}},{"tool":"browser_start"}]}`)
	out := `{"results":[{"result":{}},{"result":{}},{"result":{}},{"error":"rate limit"},{"result":{}}]}`
	chat.recordTavilyCredits(ctx, in, out)
	total, calls, err := chat.store.CreditsSince(ctx, "tavily", time.Now().Add(-time.Minute))
	if err != nil || total < 3.19 || total > 3.21 || calls["tavily_search"] != 2 || calls["tavily_extract"] != 1 {
		t.Fatalf("total=%v calls=%v err=%v; want 3.2 credits, 2 search, 1 extract (failed call not billed)", total, calls, err)
	}
}

func TestDirectPluginToolNameIsRouted(t *testing.T) {
	f, wb := startFakeWorkbench(t)
	chat := newTestChat(t, &fakeLLM{})
	chat.UseWorkbench(wb)
	out, isErr := chat.runTool(context.Background(), "tavily_usage_not_listed", []byte(`{}`))
	if !isErr || !strings.Contains(out, "unknown tool") {
		t.Errorf("unlisted name: %q", out)
	}
	directWorkbenchTools["browser_read_text"] = true
	defer delete(directWorkbenchTools, "browser_read_text")
	out, isErr = chat.runTool(context.Background(), "browser_read_text", nil)
	if isErr || !strings.Contains(out, "isi halaman") {
		t.Fatalf("direct call not routed: %q %v", out, isErr)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.executed[len(f.executed)-1] != "browser_read_text" {
		t.Errorf("executed = %v", f.executed)
	}
}
