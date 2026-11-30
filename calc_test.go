package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestCalculate(t *testing.T) {
	cases := map[string]string{
		"18378*1500000":                "27567000000",
		"round(pow(1+0.12/12, 36), 4)": "1.4308",
		"round(100*(2.5-2.1)/2.1, 2)":  "19.0500",
		"max(3, 9, 4) - min(3, 9, 4)":  "6",
		"1_000 + -5":                   "995",
	}
	for expr, want := range cases {
		in, _ := json.Marshal(map[string]string{"expression": expr})
		out, isErr := runCalculate(in)
		if isErr || !strings.HasSuffix(out, "= "+want) {
			t.Errorf("%s: got %q isErr=%v, want %s", expr, out, isErr, want)
		}
	}
	for _, bad := range []string{"os.Exit(1)", `"a"+"b"`, "x+1", "1/0", "func(){}", "2**3", "2^10"} {
		in, _ := json.Marshal(map[string]string{"expression": bad})
		if out, isErr := runCalculate(in); !isErr {
			t.Errorf("%s should fail, got %q", bad, out)
		}
	}
}

func TestForecast(t *testing.T) {
	out, isErr := runForecast([]byte(`{"values":[100,110,121,133.1],"periods":2,"label":"tahun"}`))
	if isErr {
		t.Fatal(out)
	}
	for _, want := range []string{"4 tahun data", "Pertumbuhan rata-rata majemuk: 10.00% per tahun", "tren kuat", "+1:", "+2:"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if _, isErr := runForecast([]byte(`{"values":[1,2]}`)); !isErr {
		t.Error("two points should be rejected")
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
		t.Fatalf("effort=%v, system has research prompt=%v", effort, strings.Contains(string(system), "MODE RISET"))
	}
}
