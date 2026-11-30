package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// Status mirrors status.json written every minute by
// trisatya.dev/scripts/status.sh on the VPS.
type Status struct {
	UpdatedAt time.Time          `json:"updated_at"`
	Host      Host               `json:"host"`
	Services  map[string]Service `json:"services"`
}

type Host struct {
	UptimeS    int64   `json:"uptime_s"`
	MemUsedPct int     `json:"mem_used_pct"`
	Load1      float64 `json:"load1"`
	Containers int     `json:"containers"`
}

type Service struct {
	OK bool `json:"ok"`
	MS int  `json:"ms"`
}

func ReadStatus(path string) (Status, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Status{}, err
	}
	var s Status
	if err := json.Unmarshal(b, &s); err != nil {
		return Status{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return s, nil
}

// Changes lists the services whose up/down state differs between prev and cur.
// A service seen for the first time counts as a change only when it is down.
func Changes(prev, cur Status) []string {
	var out []string
	for _, name := range sortedNames(cur.Services) {
		now := cur.Services[name]
		before, seen := prev.Services[name]
		switch {
		case seen && before.OK && !now.OK, !seen && !now.OK:
			out = append(out, "DOWN "+name)
		case seen && !before.OK && now.OK:
			out = append(out, "UP "+name+" (pulih)")
		}
	}
	for _, name := range sortedNames(prev.Services) {
		if _, ok := cur.Services[name]; !ok {
			out = append(out, "GONE "+name+" (tidak ada lagi di status.json)")
		}
	}
	return out
}

// Summary is the reply to /status.
func Summary(s Status, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "VPS status, data %s lalu\n", now.Sub(s.UpdatedAt).Round(time.Second))
	fmt.Fprintf(&b, "uptime %s, mem %d%%, load %.2f, %d container\n",
		formatUptime(s.Host.UptimeS), s.Host.MemUsedPct, s.Host.Load1, s.Host.Containers)
	for _, name := range sortedNames(s.Services) {
		svc := s.Services[name]
		switch {
		case svc.OK && svc.MS < 0: // container check, no response time
			fmt.Fprintf(&b, "\nUP   %s", name)
		case svc.OK:
			fmt.Fprintf(&b, "\nUP   %s %dms", name, svc.MS)
		default:
			fmt.Fprintf(&b, "\nDOWN %s", name)
		}
	}
	return b.String()
}

func formatUptime(secs int64) string {
	d := time.Duration(secs) * time.Second
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	return fmt.Sprintf("%dd %dh", days, hours)
}

func sortedNames(m map[string]Service) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
