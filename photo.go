package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// Photo is an image the model asked to show with its answer. Telegram fetches
// the URL itself (sendPhoto with a URL), so the VPS never downloads it.
type Photo struct {
	URL     string
	Caption string
}

const maxPhotosPerAnswer = 3

var sendPhotoTool = anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
	Name: "send_photo",
	Description: anthropic.String("Tampilkan foto ke pengguna di Telegram bersama jawabanmu. HANYA untuk " +
		"tokoh publik (pejabat, artis, atlet, pendiri perusahaan besar, tokoh sejarah), tempat, benda, " +
		"atau topik umum. Jangan pernah untuk orang biasa. URL diambil dari images pada hasil " +
		"tavily_search (include_images true). Maksimal 3 foto per jawaban."),
	InputSchema: anthropic.ToolInputSchemaParam{
		Properties: map[string]any{
			"url":     map[string]any{"type": "string", "description": "URL gambar http(s)"},
			"caption": map[string]any{"type": "string", "description": "Keterangan singkat dan sumbernya"},
		},
		Required: []string{"url"},
	},
}}

type photoBoxKey struct{}

// photoBox collects the photos for one answer; handle() sends them.
type photoBox struct{ photos []Photo }

func withPhotoBox(ctx context.Context, b *photoBox) context.Context {
	return context.WithValue(ctx, photoBoxKey{}, b)
}

func sendPhoto(ctx context.Context, input []byte) (string, bool) {
	box, _ := ctx.Value(photoBoxKey{}).(*photoBox)
	if box == nil {
		return "foto tidak bisa dikirim di sini", true
	}
	var in struct{ URL, Caption string }
	if err := json.Unmarshal(input, &in); err != nil {
		return "input tidak valid: " + err.Error(), true
	}
	u, err := url.Parse(strings.TrimSpace(in.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "URL gambar tidak valid: " + in.URL, true
	}
	if len(box.photos) >= maxPhotosPerAnswer {
		return fmt.Sprintf("batas %d foto per jawaban tercapai", maxPhotosPerAnswer), true
	}
	box.photos = append(box.photos, Photo{URL: u.String(), Caption: clip(in.Caption, 900)})
	return "foto akan dikirim bersama jawaban", false
}
