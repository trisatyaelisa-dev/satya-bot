package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// Local tools: only Wikipedia. Status, rates, calculator, forecast and web search
// come from workbench plugins (see workbench.go).
var baseTools = []anthropic.ToolUnionParam{
	{OfTool: &anthropic.ToolParam{
		Name: "wikipedia_search",
		Description: anthropic.String("Cari artikel Wikipedia. Mengembalikan sampai 5 judul beserta deskripsi " +
			"singkat dan potongan teks. Pakai untuk fakta umum: tokoh, tempat, sejarah, istilah, sains. " +
			"Lanjutkan dengan wikipedia_article untuk isi lengkapnya."),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: map[string]any{
				"query": map[string]any{"type": "string", "description": "Kata kunci pencarian"},
				"lang":  wikiLangSchema,
			},
			Required: []string{"query"},
		},
	}},
	{OfTool: &anthropic.ToolParam{
		Name: "wikipedia_article",
		Description: anthropic.String("Ambil isi artikel Wikipedia sebagai teks biasa (maksimal sekitar " +
			"12.000 karakter pertama), beserta URL-nya. Judul diambil dari hasil wikipedia_search."),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: map[string]any{
				"title": map[string]any{"type": "string", "description": "Judul artikel persis, misalnya Presiden_Indonesia"},
				"lang":  wikiLangSchema,
			},
			Required: []string{"title"},
		},
	}},
}

// Only two fixed hosts, so the model picks a language, never a URL.
var wikiLangSchema = map[string]any{
	"type":        "string",
	"enum":        []string{"id", "en"},
	"description": "id untuk Wikipedia bahasa Indonesia (default), en untuk bahasa Inggris yang lebih lengkap",
}

func (c *Chat) runTool(ctx context.Context, name string, input []byte) (string, bool) {
	if c.wb != nil && strings.HasPrefix(name, wbPrefix) {
		return c.wb.Run(ctx, name, input)
	}
	switch name {
	case "wikipedia_search":
		return c.wikipediaSearch(ctx, input)
	case "wikipedia_article":
		return c.wikipediaArticle(ctx, input)
	}
	return "unknown tool: " + name, true
}

// Wikimedia asks API clients for a User-Agent with a way to reach the
// operator: https://foundation.wikimedia.org/wiki/Policy:User-Agent_policy
const wikiUserAgent = "satya-bot/1.0 (https://github.com/trisatyaelisa-dev/satya-bot)"

const maxArticleChars = 12000

func (c *Chat) wikiBase(lang string) string {
	if c.wikiURL != "" {
		return c.wikiURL // tests
	}
	if lang != "en" {
		lang = "id"
	}
	return "https://" + lang + ".wikipedia.org"
}

func (c *Chat) wikipediaSearch(ctx context.Context, input []byte) (string, bool) {
	var in struct{ Query, Lang string }
	if err := json.Unmarshal(input, &in); err != nil || strings.TrimSpace(in.Query) == "" {
		return "input tidak valid: query wajib diisi", true
	}
	q := url.Values{"q": {in.Query}, "limit": {"5"}}
	var res struct {
		Pages []struct {
			Key         string `json:"key"`
			Title       string `json:"title"`
			Description string `json:"description"`
			Excerpt     string `json:"excerpt"`
		} `json:"pages"`
	}
	if err := c.getJSON(ctx, c.wikiBase(in.Lang)+"/w/rest.php/v1/search/page?"+q.Encode(), wikiUserAgent, &res); err != nil {
		return "pencarian Wikipedia gagal: " + err.Error(), true
	}
	if len(res.Pages) == 0 {
		return "tidak ada artikel yang cocok", false
	}
	var b strings.Builder
	for _, p := range res.Pages {
		fmt.Fprintf(&b, "- %s (judul: %s): %s. %s\n", p.Title, p.Key, p.Description, stripTags(p.Excerpt))
	}
	return b.String(), false
}

func (c *Chat) wikipediaArticle(ctx context.Context, input []byte) (string, bool) {
	var in struct{ Title, Lang string }
	if err := json.Unmarshal(input, &in); err != nil || strings.TrimSpace(in.Title) == "" {
		return "input tidak valid: title wajib diisi", true
	}
	q := url.Values{
		"action": {"query"}, "prop": {"extracts|info"}, "inprop": {"url"}, "explaintext": {"1"},
		"redirects": {"1"}, "format": {"json"}, "formatversion": {"2"}, "titles": {in.Title},
	}
	var res struct {
		Query struct {
			Pages []struct {
				Title   string `json:"title"`
				Missing bool   `json:"missing"`
				Extract string `json:"extract"`
				FullURL string `json:"fullurl"`
			} `json:"pages"`
		} `json:"query"`
	}
	if err := c.getJSON(ctx, c.wikiBase(in.Lang)+"/w/api.php?"+q.Encode(), wikiUserAgent, &res); err != nil {
		return "artikel Wikipedia gagal diambil: " + err.Error(), true
	}
	if len(res.Query.Pages) == 0 || res.Query.Pages[0].Missing {
		return "artikel tidak ditemukan: " + in.Title, true
	}
	p := res.Query.Pages[0]
	text := p.Extract
	if r := []rune(text); len(r) > maxArticleChars {
		text = string(r[:maxArticleChars]) + "\n[...dipotong]"
	}
	return fmt.Sprintf("%s\n%s\n\n%s", p.Title, p.FullURL, text), false
}

func (c *Chat) getJSON(ctx context.Context, u, agent string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", agent)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(out)
}

var htmlTag = regexp.MustCompile(`<[^>]*>`)

func stripTags(s string) string { return html.UnescapeString(htmlTag.ReplaceAllString(s, "")) }
