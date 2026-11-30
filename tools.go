package main

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// baseTools are the tools the bot runs itself: only send_photo (photo.go).
// Web search, VPS status, exchange rates, the calculator and forecasting all
// come from workbench plugins (see workbench.go).
var baseTools = []anthropic.ToolUnionParam{sendPhotoTool}

func (c *Chat) runTool(ctx context.Context, name string, input []byte) (string, bool) {
	if c.wb != nil && strings.HasPrefix(name, wbPrefix) {
		return c.wb.Run(ctx, name, input)
	}
	if name == "send_photo" {
		return sendPhoto(ctx, input)
	}
	// The model sometimes calls a workbench plugin tool by its own name
	// instead of through wb_execute_tools; route it there rather than
	// spend a round on "unknown tool".
	if c.wb != nil && directWorkbenchTools[name] {
		wrapped, err := json.Marshal(map[string]any{
			"executions": []map[string]any{{"tool": name, "args": json.RawMessage(nonEmpty(input))}},
		})
		if err != nil {
			return err.Error(), true
		}
		return c.wb.Run(ctx, wbPrefix+"execute_tools", wrapped)
	}
	return "unknown tool: " + name, true
}

// directWorkbenchTools are plugin tools named in the prompt.
var directWorkbenchTools = map[string]bool{
	"tavily_search": true, "tavily_extract": true, "exchange_rate_latest": true,
	"calculator_evaluate": true, "calculator_forecast": true, "vps_status_get": true,
}

func nonEmpty(b []byte) []byte {
	if len(b) == 0 {
		return []byte("{}")
	}
	return b
}
