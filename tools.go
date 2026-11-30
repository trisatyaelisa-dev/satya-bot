package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// Tools the model may call. Each one only reads fixed data sources; none
// takes a URL, so the model cannot be steered into requests against services
// on the VPS (grafana, keycloak on 127.0.0.1).
var baseTools = []anthropic.ToolUnionParam{
	calculateTool,
	forecastTool,
	{OfTool: &anthropic.ToolParam{
		Name: "get_vps_status",
		Description: anthropic.String("Baca status VPS terbaru: uptime, memori, load, jumlah container, " +
			"dan status up/down tiap service beserta waktu respons. Data diperbarui tiap menit."),
		InputSchema: anthropic.ToolInputSchemaParam{Properties: map[string]any{}},
	}},
	{OfTool: &anthropic.ToolParam{
		Name: "get_exchange_rate",
		Description: anthropic.String("Kurs referensi harian European Central Bank (lewat Frankfurter API) " +
			"untuk sekitar 30 mata uang utama, termasuk USD, EUR, SGD, JPY, IDR. Terbit tiap hari kerja; " +
			"hasil menyertakan tanggal kurs. Bukan kurs jual/beli bank."),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: map[string]any{
				"from":   map[string]any{"type": "string", "description": "Kode ISO 4217 asal, misalnya USD"},
				"to":     map[string]any{"type": "string", "description": "Satu atau beberapa kode tujuan dipisah koma, misalnya IDR atau IDR,SGD"},
				"amount": map[string]any{"type": "number", "description": "Jumlah yang dikonversi, default 1"},
			},
			Required: []string{"from", "to"},
		},
	}},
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
	case "get_vps_status":
		return c.vpsStatus()
	case "get_exchange_rate":
		return c.exchangeRate(ctx, input)
	case "calculate":
		return runCalculate(input)
	case "forecast":
		return runForecast(input)
	case "wikipedia_search":
		return c.wikipediaSearch(ctx, input)
	case "wikipedia_article":
		return c.wikipediaArticle(ctx, input)
	case "web_search", "web_fetch":
		if c.tavilyKey == "" {
			break
		}
		if name == "web_search" {
			return c.webSearch(ctx, input)
		}
		return c.webFetch(ctx, input)
	}
	return "unknown tool: " + name, true
}

func (c *Chat) vpsStatus() (string, bool) {
	raw, err := os.ReadFile(c.statusFile)
	if err != nil {
		return "status.json tidak bisa dibaca: " + err.Error(), true
	}
	var s Status
	if err := json.Unmarshal(raw, &s); err != nil {
		return "status.json rusak: " + err.Error(), true
	}
	return fmt.Sprintf("Sekarang %s. Data diambil %s lalu.\n%s",
		time.Now().UTC().Format(time.RFC3339), time.Since(s.UpdatedAt).Round(time.Second), raw), false
}

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

func (c *Chat) exchangeRate(ctx context.Context, input []byte) (string, bool) {
	var in struct {
		From   string  `json:"from"`
		To     string  `json:"to"`
		Amount float64 `json:"amount"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return "input tidak valid: " + err.Error(), true
	}
	from := strings.ToUpper(strings.TrimSpace(in.From))
	var to []string
	for _, code := range strings.Split(in.To, ",") {
		code = strings.ToUpper(strings.TrimSpace(code))
		if !currencyCode.MatchString(code) {
			return fmt.Sprintf("kode mata uang tidak valid: %q", code), true
		}
		to = append(to, code)
	}
	if !currencyCode.MatchString(from) {
		return fmt.Sprintf("kode mata uang tidak valid: %q", from), true
	}
	if in.Amount <= 0 {
		in.Amount = 1
	}

	q := url.Values{"from": {from}, "to": {strings.Join(to, ",")}, "amount": {fmt.Sprint(in.Amount)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.ratesURL+"/latest?"+q.Encode(), nil)
	if err != nil {
		return err.Error(), true
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return "layanan kurs tidak bisa dihubungi: " + err.Error(), true
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "gagal membaca respons kurs: " + err.Error(), true
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("layanan kurs menjawab HTTP %d: %s (mata uang tidak didukung?)", resp.StatusCode, body), true
	}
	return "Sumber: kurs referensi ECB via api.frankfurter.dev. " + string(body), false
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

// webSearchTool is offered only when TAVILY_API_KEY is set. Each call is one
// Tavily credit (search_depth basic); the free plan has 1,000 a month.
var webSearchTool = anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
	Name: "web_search",
	Description: anthropic.String("Cari di web (Tavily). Mengembalikan sampai 5 hasil: judul, URL, " +
		"tanggal terbit kalau ada, dan cuplikan isi. Untuk berita pilih topic news; untuk harga saham, " +
		"komoditas, atau kripto pilih finance."),
	InputSchema: anthropic.ToolInputSchemaParam{
		Properties: map[string]any{
			"query": map[string]any{"type": "string", "description": "Kata kunci pencarian"},
			"topic": map[string]any{"type": "string", "enum": []string{"general", "news", "finance"},
				"description": "Default general"},
			"time_range": map[string]any{"type": "string", "enum": []string{"day", "week", "month", "year"},
				"description": "Batasi ke hasil terbaru, opsional"},
			"depth": map[string]any{"type": "string", "enum": []string{"basic", "advanced"},
				"description": "advanced: cuplikan lebih banyak dan relevan per sumber, 2 kredit. Default basic (1 kredit)"},
			"max_results": map[string]any{"type": "integer", "description": "1-10, default 5"},
		},
		Required: []string{"query"},
	},
}}

func (c *Chat) webSearch(ctx context.Context, input []byte) (string, bool) {
	var in struct {
		Query      string `json:"query"`
		Topic      string `json:"topic"`
		TimeRange  string `json:"time_range"`
		Depth      string `json:"depth"`
		MaxResults int    `json:"max_results"`
	}
	if err := json.Unmarshal(input, &in); err != nil || strings.TrimSpace(in.Query) == "" {
		return "input tidak valid: query wajib diisi", true
	}
	body := map[string]any{
		"query":                  in.Query,
		"search_depth":           "basic",
		"max_results":            5,
		"include_answer":         false,
		"include_published_date": true,
	}
	switch in.Topic {
	case "news", "finance":
		body["topic"] = in.Topic
	}
	if in.Depth == "advanced" {
		body["search_depth"] = "advanced"
	}
	if in.MaxResults >= 1 && in.MaxResults <= 10 {
		body["max_results"] = in.MaxResults
	}
	switch in.TimeRange {
	case "day", "week", "month", "year":
		body["time_range"] = in.TimeRange
	}
	var res struct {
		Results []struct {
			Title         string `json:"title"`
			URL           string `json:"url"`
			Content       string `json:"content"`
			PublishedDate string `json:"published_date"`
		} `json:"results"`
	}
	if err := c.tavily(ctx, "/search", body, &res); err != nil {
		return "pencarian web gagal: " + err.Error(), true
	}
	if len(res.Results) == 0 {
		return "tidak ada hasil", false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Hasil pencarian per %s:\n", time.Now().UTC().Format("2006-01-02"))
	for i, r := range res.Results {
		fmt.Fprintf(&b, "%d. %s\n   %s\n", i+1, r.Title, r.URL)
		if r.PublishedDate != "" {
			fmt.Fprintf(&b, "   terbit: %s\n", r.PublishedDate)
		}
		fmt.Fprintf(&b, "   %s\n", strings.TrimSpace(r.Content))
	}
	return b.String(), false
}

// webFetchTool reads one page through Tavily Extract. The fetch happens on
// Tavily's side, so a URL like http://127.0.0.1:3000 cannot reach services
// on this VPS. 1 credit per 5 successful pages (extract_depth basic).
var webFetchTool = anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
	Name: "web_fetch",
	Description: anthropic.String("Buka satu halaman web (biasanya URL dari hasil web_search) dan ambil " +
		"isinya sebagai teks. Isi query agar yang diambil hanya bagian yang relevan."),
	InputSchema: anthropic.ToolInputSchemaParam{
		Properties: map[string]any{
			"url":   map[string]any{"type": "string", "description": "URL lengkap http(s)"},
			"query": map[string]any{"type": "string", "description": "Apa yang dicari di halaman itu, opsional"},
		},
		Required: []string{"url"},
	},
}}

func (c *Chat) webFetch(ctx context.Context, input []byte) (string, bool) {
	var in struct{ URL, Query string }
	if err := json.Unmarshal(input, &in); err != nil {
		return "input tidak valid: " + err.Error(), true
	}
	u, err := url.Parse(strings.TrimSpace(in.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "URL tidak valid: " + in.URL, true
	}
	body := map[string]any{"urls": []string{u.String()}, "extract_depth": "basic", "format": "text"}
	if q := strings.TrimSpace(in.Query); q != "" {
		body["query"] = q
		body["chunks_per_source"] = 5
	}
	var res struct {
		Results []struct {
			URL        string `json:"url"`
			RawContent string `json:"raw_content"`
		} `json:"results"`
		FailedResults []struct {
			URL   string `json:"url"`
			Error string `json:"error"`
		} `json:"failed_results"`
	}
	if err := c.tavily(ctx, "/extract", body, &res); err != nil {
		return "halaman gagal dibuka: " + err.Error(), true
	}
	if len(res.Results) == 0 {
		reason := "tidak ada isi"
		if len(res.FailedResults) > 0 {
			reason = res.FailedResults[0].Error
		}
		return "halaman gagal dibuka: " + reason, true
	}
	text := res.Results[0].RawContent
	if r := []rune(text); len(r) > maxArticleChars {
		text = string(r[:maxArticleChars]) + "\n[...dipotong]"
	}
	return res.Results[0].URL + "\n\n" + text, false
}

// tavily POSTs a JSON body to a Tavily endpoint and decodes the response.
func (c *Chat) tavily(ctx context.Context, path string, body, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tavilyURL+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.tavilyKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return stripURL(err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
	case 401:
		return errors.New("TAVILY_API_KEY ditolak")
	case 429, 432, 433:
		return fmt.Errorf("kuota/limit Tavily habis (HTTP %d)", resp.StatusCode)
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	return fmt.Errorf("HTTP %d %s", resp.StatusCode, msg)
}
