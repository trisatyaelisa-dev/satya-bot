package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Workbench connects the bot to a workbench MCP server (mcp.trisatya.dev):
// its meta-tools are offered to the model under a "wb_" prefix, and every
// plugin tool the model wants to run is checked against a side-effect policy
// first.
//
// The policy matters because the model reads untrusted web pages, and
// workbench holds the owner's logged-in browser profile and OAuth tokens. A
// page that says "click send" or "email this to ..." must not be able to make
// the bot do it. So only tools labelled "read" run, plus a short list of
// "write" browser tools that just open and close tabs.
type Workbench struct {
	url    string
	key    string
	client *http.Client

	mu      sync.Mutex
	session *mcp.ClientSession
	effects map[string]string // plugin tool -> "read" | "write" | "destructive"
	tools   []anthropic.ToolUnionParam
}

const wbPrefix = "wb_"

// Meta-tools the model may call. connect, wait_for_connection, get_auth_url
// and curl_session are left out: connecting accounts is done in the portal,
// and curl_session sends raw requests with the user's credentials.
var wbMetaTools = map[string]bool{
	"search_tools":      true,
	"get_tool_schema":   true,
	"execute_tools":     true,
	"list_integrations": true,
}

// Write tools allowed despite their label: they only open, navigate and close
// a tab. Clicking, typing, uploads and browser_evaluate stay blocked.
var wbAllowedWrites = map[string]bool{
	"browser_start":    true,
	"browser_navigate": true,
	"browser_close":    true,
}

const wbMaxResultChars = 20000

func NewWorkbench(url, key string) *Workbench {
	return &Workbench{
		url:     url,
		key:     key,
		client:  &http.Client{Timeout: 90 * time.Second, Transport: wbAuth{key: key}},
		effects: map[string]string{},
	}
}

// wbAuth adds the API key header. workbench checks x-workbench-api-key; a key
// sent as Authorization: Bearer is not accepted.
type wbAuth struct{ key string }

func (a wbAuth) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("x-workbench-api-key", a.key)
	r.Header.Set("User-Agent", userAgent)
	return http.DefaultTransport.RoundTrip(r)
}

// Start connects and loads the meta-tool list. The bot keeps running without
// workbench if this fails.
func (w *Workbench) Start(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	s, err := w.connectLocked(ctx)
	if err != nil {
		return err
	}
	res, err := s.ListTools(ctx, nil)
	if err != nil {
		return fmt.Errorf("list tools: %w", err)
	}
	var tools []anthropic.ToolUnionParam
	for _, t := range res.Tools {
		if !wbMetaTools[t.Name] {
			continue
		}
		tools = append(tools, anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
			Name:        wbPrefix + t.Name,
			Description: anthropic.String("[workbench] " + t.Description),
			InputSchema: toAnthropicSchema(t.InputSchema),
		}})
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].OfTool.Name < tools[j].OfTool.Name })
	if len(tools) == 0 {
		return errors.New("workbench offered none of the expected meta-tools")
	}
	w.tools = tools
	return nil
}

func (w *Workbench) Tools() []anthropic.ToolUnionParam { return w.tools }

// Close ends the MCP session.
func (w *Workbench) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.session != nil {
		w.session.Close()
		w.session = nil
	}
}

func (w *Workbench) connectLocked(ctx context.Context) (*mcp.ClientSession, error) {
	if w.session != nil {
		return w.session, nil
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "satya-bot", Version: "1"}, nil)
	// No standalone SSE stream: the bot never needs server-initiated
	// messages, and the 90s client timeout would cut that long-lived GET.
	s, err := c.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: w.url, HTTPClient: w.client, DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("connect %s: %w", w.url, err)
	}
	w.session = s
	return s, nil
}

// call runs a meta-tool, reconnecting once if the session has gone away
// (workbench restarted or the session expired).
func (w *Workbench) call(ctx context.Context, name string, args any) (string, bool, error) {
	for attempt := 0; ; attempt++ {
		w.mu.Lock()
		s, err := w.connectLocked(ctx)
		w.mu.Unlock()
		if err != nil {
			return "", true, err
		}
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		var rpcErr *jsonrpc.Error
		if errors.As(err, &rpcErr) {
			// The server answered, e.g. "Invalid arguments": the session is
			// fine and the model should see the message and fix its call.
			return rpcErr.Message, true, nil
		}
		if err != nil {
			w.mu.Lock()
			if w.session == s {
				w.session.Close()
				w.session = nil
			}
			w.mu.Unlock()
			if attempt == 0 && ctx.Err() == nil {
				slog.Warn("workbench call failed, reconnecting", "tool", name, "err", err)
				continue
			}
			return "", true, err
		}
		var b strings.Builder
		for _, c := range res.Content {
			if t, ok := c.(*mcp.TextContent); ok {
				b.WriteString(t.Text)
			}
		}
		return b.String(), res.IsError, nil
	}
}

// Run executes a wb_ tool the model asked for.
func (w *Workbench) Run(ctx context.Context, name string, input []byte) (string, bool) {
	meta := strings.TrimPrefix(name, wbPrefix)
	if !wbMetaTools[meta] {
		return "tool workbench tidak diizinkan: " + meta, true
	}
	var args map[string]any
	if err := json.Unmarshal(input, &args); err != nil {
		return "input tidak valid: " + err.Error(), true
	}
	if meta == "execute_tools" {
		if blocked := w.blocked(ctx, args); len(blocked) > 0 {
			return "Ditolak oleh kebijakan satya-bot (hanya tool baca, plus browser_start/navigate/close): " +
				strings.Join(blocked, ", ") + ". Jangan coba lagi; kalau perlu, minta pengguna melakukannya sendiri.", true
		}
	}
	out, isErr, err := w.call(ctx, meta, args)
	if err != nil {
		return "workbench gagal: " + err.Error(), true
	}
	if r := []rune(out); len(r) > wbMaxResultChars {
		out = string(r[:wbMaxResultChars]) + "\n[...dipotong]"
	}
	return out, isErr
}

// blocked returns the tools in an execute_tools call that the policy refuses.
func (w *Workbench) blocked(ctx context.Context, args map[string]any) []string {
	execs, _ := args["executions"].([]any)
	if len(execs) == 0 {
		return []string{"(executions kosong)"}
	}
	var out []string
	for _, e := range execs {
		m, _ := e.(map[string]any)
		tool, _ := m["tool"].(string)
		effect := w.effect(ctx, tool)
		if effect != "read" && !wbAllowedWrites[tool] {
			out = append(out, fmt.Sprintf("%s (%s)", tool, effect))
		}
	}
	return out
}

// effect looks up a plugin tool's side-effect label with get_tool_schema and
// caches it. Unknown or failed lookups count as destructive.
func (w *Workbench) effect(ctx context.Context, tool string) string {
	if tool == "" {
		return "destructive"
	}
	w.mu.Lock()
	e, ok := w.effects[tool]
	w.mu.Unlock()
	if ok {
		return e
	}
	out, isErr, err := w.call(ctx, "get_tool_schema", map[string]any{"tool": tool})
	if err != nil || isErr {
		return "destructive"
	}
	var res struct {
		Effect string `json:"effect"`
	}
	if json.Unmarshal([]byte(out), &res) != nil || res.Effect == "" {
		res.Effect = "destructive"
	}
	w.mu.Lock()
	w.effects[tool] = res.Effect
	w.mu.Unlock()
	return res.Effect
}

// toAnthropicSchema converts an MCP tool's JSON Schema to the SDK's type.
func toAnthropicSchema(s any) anthropic.ToolInputSchemaParam {
	var m map[string]any
	if raw, err := json.Marshal(s); err == nil {
		_ = json.Unmarshal(raw, &m)
	}
	p := anthropic.ToolInputSchemaParam{Properties: m["properties"], ExtraFields: map[string]any{}}
	if p.Properties == nil {
		p.Properties = map[string]any{}
	}
	if req, ok := m["required"].([]any); ok {
		for _, r := range req {
			if s, ok := r.(string); ok {
				p.Required = append(p.Required, s)
			}
		}
	}
	for k, v := range m {
		switch k {
		case "properties", "required", "type", "$schema":
		default:
			p.ExtraFields[k] = v
		}
	}
	return p
}
