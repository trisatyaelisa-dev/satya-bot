package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// Two tools that move arithmetic out of the model, where a small model makes
// mistakes with long numbers, into exact code.

var calculateTool = anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
	Name: "calculate",
	Description: anthropic.String("Hitung ekspresi matematika dengan tepat. Operator + - * / % dan kurung; " +
		"fungsi pow(x,y), sqrt, abs, round(x,digit), floor, ceil, ln, log10, exp, min, max. " +
		"Contoh: 18378*1500000, pow(1+0.12/12, 36), round(100*(2.5-2.1)/2.1, 2). " +
		"Pakai untuk setiap hitungan angka: bunga, cicilan, persen, konversi, selisih."),
	InputSchema: anthropic.ToolInputSchemaParam{
		Properties: map[string]any{
			"expression": map[string]any{"type": "string", "description": "Ekspresi, tanpa satuan atau pemisah ribuan"},
		},
		Required: []string{"expression"},
	},
}}

var forecastTool = anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
	Name: "forecast",
	Description: anthropic.String("Analisis tren deret angka berurutan waktu (misalnya harga bulanan, " +
		"jumlah pengguna per tahun) dan proyeksikan ke depan: regresi linear dengan R² dan rentang " +
		"prediksi ±1,28σ (~80%), CAGR, rata-rata, perubahan terakhir. Data harus dari sumber nyata " +
		"(tool lain atau pengguna), jangan dikarang. Minimal 3 titik."),
	InputSchema: anthropic.ToolInputSchemaParam{
		Properties: map[string]any{
			"values":  map[string]any{"type": "array", "items": map[string]any{"type": "number"}, "description": "Nilai berurutan dari terlama ke terbaru, jarak waktu sama"},
			"periods": map[string]any{"type": "integer", "description": "Berapa periode ke depan diproyeksikan, default 3, maksimal 24"},
			"label":   map[string]any{"type": "string", "description": "Nama periode, misalnya bulan atau tahun"},
		},
		Required: []string{"values"},
	},
}}

func runCalculate(input []byte) (string, bool) {
	var in struct{ Expression string }
	if err := json.Unmarshal(input, &in); err != nil {
		return "input tidak valid: " + err.Error(), true
	}
	v, err := evalExpr(in.Expression)
	if err != nil {
		return "tidak bisa dihitung: " + err.Error(), true
	}
	return fmt.Sprintf("%s = %s", in.Expression, formatNumber(v)), false
}

// evalExpr evaluates arithmetic with Go's expression parser. Only number
// literals, the operators below, parentheses and a fixed set of functions are
// accepted; anything else is an error, so no code can run.
func evalExpr(src string) (float64, error) {
	src = strings.TrimSpace(src)
	// In Go syntax ^ is XOR with additive precedence, so 2*3^2 would parse as
	// (2*3)^2. Refuse it rather than compute the wrong thing.
	if strings.Contains(src, "^") || strings.Contains(src, "**") {
		return 0, fmt.Errorf("pakai pow(x, y) untuk pangkat")
	}
	expr, err := parser.ParseExpr(src)
	if err != nil {
		return 0, fmt.Errorf("ekspresi tidak valid")
	}
	v, err := eval(expr)
	if err == nil && (math.IsNaN(v) || math.IsInf(v, 0)) {
		err = fmt.Errorf("hasil tidak terdefinisi (pembagian dengan nol?)")
	}
	return v, err
}

func eval(e ast.Expr) (float64, error) {
	switch n := e.(type) {
	case *ast.BasicLit:
		if n.Kind != token.INT && n.Kind != token.FLOAT {
			return 0, fmt.Errorf("hanya angka yang didukung: %s", n.Value)
		}
		return strconv.ParseFloat(strings.ReplaceAll(n.Value, "_", ""), 64)
	case *ast.ParenExpr:
		return eval(n.X)
	case *ast.UnaryExpr:
		x, err := eval(n.X)
		if err != nil {
			return 0, err
		}
		switch n.Op {
		case token.SUB:
			return -x, nil
		case token.ADD:
			return x, nil
		}
	case *ast.BinaryExpr:
		x, err := eval(n.X)
		if err != nil {
			return 0, err
		}
		y, err := eval(n.Y)
		if err != nil {
			return 0, err
		}
		switch n.Op {
		case token.ADD:
			return x + y, nil
		case token.SUB:
			return x - y, nil
		case token.MUL:
			return x * y, nil
		case token.QUO:
			return x / y, nil
		case token.REM:
			return math.Mod(x, y), nil
		}
	case *ast.CallExpr:
		name, ok := n.Fun.(*ast.Ident)
		if !ok {
			break
		}
		args := make([]float64, len(n.Args))
		for i, a := range n.Args {
			v, err := eval(a)
			if err != nil {
				return 0, err
			}
			args[i] = v
		}
		return callFunc(name.Name, args)
	case *ast.Ident:
		switch n.Name {
		case "pi":
			return math.Pi, nil
		case "e":
			return math.E, nil
		}
		return 0, fmt.Errorf("nama tidak dikenal: %s", n.Name)
	}
	return 0, fmt.Errorf("bagian ekspresi tidak didukung")
}

func callFunc(name string, a []float64) (float64, error) {
	one := func(f func(float64) float64) (float64, error) {
		if len(a) != 1 {
			return 0, fmt.Errorf("%s butuh 1 argumen", name)
		}
		return f(a[0]), nil
	}
	switch name {
	case "sqrt":
		return one(math.Sqrt)
	case "abs":
		return one(math.Abs)
	case "floor":
		return one(math.Floor)
	case "ceil":
		return one(math.Ceil)
	case "ln":
		return one(math.Log)
	case "log10":
		return one(math.Log10)
	case "exp":
		return one(math.Exp)
	case "pow":
		if len(a) != 2 {
			return 0, fmt.Errorf("pow butuh 2 argumen")
		}
		return math.Pow(a[0], a[1]), nil
	case "round":
		switch len(a) {
		case 1:
			return math.Round(a[0]), nil
		case 2:
			p := math.Pow(10, a[1])
			return math.Round(a[0]*p) / p, nil
		}
		return 0, fmt.Errorf("round butuh 1 atau 2 argumen")
	case "min", "max":
		if len(a) == 0 {
			return 0, fmt.Errorf("%s butuh argumen", name)
		}
		s := append([]float64(nil), a...)
		sort.Float64s(s)
		if name == "min" {
			return s[0], nil
		}
		return s[len(s)-1], nil
	}
	return 0, fmt.Errorf("fungsi tidak dikenal: %s", name)
}

func runForecast(input []byte) (string, bool) {
	var in struct {
		Values  []float64 `json:"values"`
		Periods int       `json:"periods"`
		Label   string    `json:"label"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return "input tidak valid: " + err.Error(), true
	}
	n := len(in.Values)
	if n < 3 {
		return "butuh minimal 3 nilai", true
	}
	if in.Periods <= 0 {
		in.Periods = 3
	}
	in.Periods = min(in.Periods, 24)
	if in.Label == "" {
		in.Label = "periode"
	}

	// Least squares on x = 0..n-1.
	var sx, sy, sxx, sxy float64
	for i, y := range in.Values {
		x := float64(i)
		sx, sy, sxx, sxy = sx+x, sy+y, sxx+x*x, sxy+x*y
	}
	fn := float64(n)
	slope := (fn*sxy - sx*sy) / (fn*sxx - sx*sx)
	intercept := (sy - slope*sx) / fn
	mean := sy / fn
	var ssRes, ssTot float64
	for i, y := range in.Values {
		r := y - (intercept + slope*float64(i))
		ssRes += r * r
		ssTot += (y - mean) * (y - mean)
	}
	r2 := 1.0
	if ssTot > 0 {
		r2 = 1 - ssRes/ssTot
	}
	sigma := 0.0
	if n > 2 {
		sigma = math.Sqrt(ssRes / float64(n-2))
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%d %s data, rata-rata %s, terakhir %s.\n", n, in.Label, formatNumber(mean), formatNumber(in.Values[n-1]))
	first, last := in.Values[0], in.Values[n-1]
	if first > 0 && last > 0 {
		cagr := math.Pow(last/first, 1/float64(n-1)) - 1
		fmt.Fprintf(&b, "Pertumbuhan rata-rata majemuk: %.2f%% per %s.\n", cagr*100, in.Label)
	}
	if prev := in.Values[n-2]; prev != 0 {
		fmt.Fprintf(&b, "Perubahan %s terakhir: %.2f%%.\n", in.Label, (last-prev)/math.Abs(prev)*100)
	}
	fmt.Fprintf(&b, "Tren linear: %s per %s, R² %.2f (%s).\n", formatNumber(slope), in.Label, r2, fitWord(r2))
	b.WriteString("Proyeksi linear (rentang ~80%):\n")
	for k := 1; k <= in.Periods; k++ {
		x := float64(n - 1 + k)
		y := intercept + slope*x
		// Widen the band with distance from the data, like a prediction interval.
		se := sigma * math.Sqrt(1+1/fn+math.Pow(x-sx/fn, 2)/(sxx-sx*sx/fn))
		fmt.Fprintf(&b, "+%d: %s (%s sampai %s)\n", k, formatNumber(y), formatNumber(y-1.28*se), formatNumber(y+1.28*se))
	}
	b.WriteString("Catatan: proyeksi hanya meneruskan pola data; tidak memperhitungkan kejadian baru.")
	return b.String(), false
}

func fitWord(r2 float64) string {
	switch {
	case r2 >= 0.8:
		return "tren kuat"
	case r2 >= 0.5:
		return "tren sedang"
	}
	return "tren lemah, proyeksi kurang bisa diandalkan"
}

func formatNumber(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return strconv.FormatFloat(v, 'f', 0, 64)
	}
	return strconv.FormatFloat(v, 'f', 4, 64)
}
