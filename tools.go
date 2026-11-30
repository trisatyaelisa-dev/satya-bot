package main

import (
	"context"
	"encoding/json"
	"fmt"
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
var tools = []anthropic.ToolUnionParam{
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
}

func (c *Chat) runTool(ctx context.Context, name string, input []byte) (string, bool) {
	switch name {
	case "get_vps_status":
		return c.vpsStatus()
	case "get_exchange_rate":
		return c.exchangeRate(ctx, input)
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
