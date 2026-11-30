package main

import (
	"context"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// baseTools are the tools the bot runs itself. There are none: web search,
// VPS status, exchange rates, the calculator and forecasting all come from
// workbench plugins (see workbench.go), so search goes through one engine.
var baseTools []anthropic.ToolUnionParam

func (c *Chat) runTool(ctx context.Context, name string, input []byte) (string, bool) {
	if c.wb != nil && strings.HasPrefix(name, wbPrefix) {
		return c.wb.Run(ctx, name, input)
	}
	return "unknown tool: " + name, true
}
