package policy

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// series builds an Alpha Vantage style body, newest point first, 4-space indented.
func series(n int, size string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "{\n    \"Meta Data\": {\n        \"1. Information\": \"Daily Prices\",\n        \"2. Symbol\": \"IBM\",\n        \"4. Output Size\": %q,\n        \"5. Time Zone\": \"US/Eastern\"\n    },\n    \"Time Series (Daily)\": {", size)
	d := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, "\n        %q: {\"1. open\": \"%d.0\", \"4. close\": \"%d.5\"}", d.AddDate(0, 0, -i).Format("2006-01-02"), i, i)
	}
	b.WriteString("\n    }\n}")
	return b.String()
}

func TestDeriveCompactJSON(t *testing.T) {
	out, ok := DeriveCompact([]byte(series(250, "Full size")))
	if !ok {
		t.Fatal("not derived")
	}
	var v struct {
		Meta map[string]string            `json:"Meta Data"`
		TS   map[string]map[string]string `json:"Time Series (Daily)"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out)
	}
	if len(v.TS) != 100 || v.Meta["4. Output Size"] != "Compact" || v.Meta["2. Symbol"] != "IBM" || v.Meta["5. Time Zone"] != "US/Eastern" {
		t.Fatalf("points=%d meta=%v", len(v.TS), v.Meta)
	}
	if v.TS["2026-12-11"]["1. open"] != "0.0" || v.TS["2026-09-03"]["1. open"] != "99.0" || v.TS["2026-09-02"] != nil {
		t.Fatal("wrong window: must be the newest 100 points")
	}
	// the original order (newest first), the metadata order and the field order are preserved
	s := string(out)
	if !(strings.Index(s, "2026-12-11") < strings.Index(s, "2026-12-10") && strings.Index(s, "1. Information") < strings.Index(s, "2. Symbol")) {
		t.Fatalf("order lost:\n%.400s", s)
	}
	if strings.Contains(s, "Full size") {
		t.Fatal("output size not rewritten")
	}
}

func TestDeriveCompactMatchesNativeCompact(t *testing.T) {
	var native, derived any
	out, _ := DeriveCompact([]byte(series(300, "Full size")))
	json.Unmarshal(out, &derived)
	json.Unmarshal([]byte(series(100, "Compact")), &native)
	if fmt.Sprint(native) != fmt.Sprint(derived) {
		t.Fatal("derived compact differs from what upstream compact looks like")
	}
}

func TestDeriveCompactSmallAndBad(t *testing.T) {
	out, ok := DeriveCompact([]byte(series(40, "Full size")))
	var v map[string]map[string]any
	if !ok || json.Unmarshal(out, &v) != nil || len(v["Time Series (Daily)"]) != 40 {
		t.Fatal("fewer than 100 points are kept whole")
	}
	for _, bad := range []string{``, `{"Global Quote":{}}`, `{"Time Series (Daily)":{}}`, `{"Time Series (Daily)":`, `{"Meta Data":3,"Time Series (Daily)":{"a":{}}}`, `<html>`, "just text\n"} {
		if _, ok := DeriveCompact([]byte(bad)); ok {
			t.Errorf("%q must not be derived", bad)
		}
	}
}

func TestDeriveCompactCSV(t *testing.T) {
	var b strings.Builder
	b.WriteString("timestamp,open,close\n")
	for i := 0; i < 250; i++ {
		fmt.Fprintf(&b, "2026-01-%02d,%d,%d\n", 1+i%28, i, i)
	}
	out, ok := DeriveCompact([]byte(b.String()))
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if !ok || len(lines) != 101 || lines[0] != "timestamp,open,close" || !strings.HasSuffix(lines[100], ",99,99") {
		t.Fatalf("ok=%v lines=%d", ok, len(lines))
	}
}

func TestCanDeriveCompact(t *testing.T) {
	c := func(fn string, p map[string][]string) bool { return CanDeriveCompact(fn, p) }
	if !c("TIME_SERIES_DAILY", map[string][]string{"outputsize": {"compact"}}) {
		t.Fatal("daily compact")
	}
	if c("TIME_SERIES_DAILY", map[string][]string{"outputsize": {"full"}}) || c("GLOBAL_QUOTE", map[string][]string{"outputsize": {"compact"}}) ||
		c("TIME_SERIES_INTRADAY", map[string][]string{"outputsize": {"compact"}, "month": {"2026-01"}}) {
		t.Fatal("must not derive")
	}
}
