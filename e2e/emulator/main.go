// Command emulator is a deterministic Alpha Vantage look-alike for the e2e suite.
// Control endpoints: POST /_emu/mode?mode=ok|error|ratelimit|down|garbage, POST /_emu/reset, GET /_emu/stats.
package main

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type emu struct {
	mu       sync.Mutex
	key      string
	mode     string
	seq      int
	arrivals []int64        // unix micro
	keysSeen map[string]int // apikey -> count
	byFn     map[string]int // function -> count
	bySymbol map[string]int
}

func (e *emu) reset() {
	e.mode, e.seq, e.arrivals = "ok", 0, nil
	e.keysSeen, e.byFn, e.bySymbol = map[string]int{}, map[string]int{}, map[string]int{}
}

// day returns the date i days before a fixed latest trading day.
func day(i int) string {
	return time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -i).Format("2006-01-02")
}

func base(sym string) float64 {
	h := fnv.New32a()
	h.Write([]byte(sym))
	return 50 + float64(h.Sum32()%10000)/100
}

func (e *emu) query(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	fn, sym, key := q.Get("function"), q.Get("symbol"), q.Get("apikey")
	e.mu.Lock()
	e.arrivals = append(e.arrivals, time.Now().UnixMicro())
	e.keysSeen[key]++
	e.byFn[fn]++
	e.bySymbol[sym]++
	e.seq++
	seq, mode := e.seq, e.mode
	e.mu.Unlock()

	switch mode {
	case "down":
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	case "garbage":
		fmt.Fprint(w, "<html><body>Bad gateway</body></html>")
		return
	case "ratelimit":
		fmt.Fprint(w, `{"Note": "Thank you for using Alpha Vantage! Our standard API call frequency is 5 calls per minute and 25 calls per day."}`)
		return
	case "error":
		fmt.Fprint(w, `{"Error Message": "Invalid API call. Please retry or visit the documentation (https://www.alphavantage.co/documentation/) for GLOBAL_QUOTE."}`)
		return
	}
	if key != e.key {
		fmt.Fprint(w, `{"Error Message": "the parameter apikey is invalid or missing. Please claim your free API key on (https://www.alphavantage.co/support/#api-key). It should take less than 20 seconds."}`)
		return
	}
	if fn == "" {
		fmt.Fprint(w, `{"Error Message": "This API function () does not exist."}`)
		return
	}
	price := base(sym) + float64(seq)/10000 // the sequence shows which fetch produced a body
	n, size := 100, "Compact"
	if q.Get("outputsize") == "full" {
		n, size = 250, "Full size"
	}
	if q.Get("datatype") == "csv" || fn == "LISTING_STATUS" {
		w.Header().Set("Content-Type", "text/csv")
		if fn == "TIME_SERIES_DAILY" {
			fmt.Fprint(w, "timestamp,open,high,low,close,volume\n")
			for i := 0; i < n; i++ {
				fmt.Fprintf(w, "%s,%.4f,%.4f,%.4f,%.4f,%d\n", day(i), price, price, price, price, 1000+seq)
			}
			return
		}
		fmt.Fprintf(w, "timestamp,open,high,low,close,volume\n2025-01-03,%.4f,%.4f,%.4f,%.4f,%d\n2025-01-02,1,2,0.5,1.5,100\n", price, price, price, price, 1000+seq)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch fn {
	case "GLOBAL_QUOTE":
		json.NewEncoder(w).Encode(map[string]any{"Global Quote": map[string]string{
			"01. symbol": strings.ToUpper(sym), "05. price": fmt.Sprintf("%.4f", price), "09. change": "0.1000"}})
	case "TIME_SERIES_DAILY": // newest first, like the real API
		fmt.Fprintf(w, `{"Meta Data":{"1. Information":"Daily Prices","2. Symbol":%q,"4. Output Size":%q},"Time Series (Daily)":{`, strings.ToUpper(sym), size)
		for i := 0; i < n; i++ {
			if i > 0 {
				fmt.Fprint(w, ",")
			}
			fmt.Fprintf(w, `%q:{"1. open":"%.4f","4. close":"%.4f"}`, day(i), price, price)
		}
		fmt.Fprint(w, "}}")
	default:
		json.NewEncoder(w).Encode(map[string]any{"function": fn, "symbol": sym, "interval": q.Get("interval"), "price": price})
	}
}

func main() {
	e := &emu{key: os.Getenv("EMU_KEY")}
	e.reset()
	mux := http.NewServeMux()
	mux.HandleFunc("/query", e.query)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok\n") })
	mux.HandleFunc("/_emu/mode", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.mode = r.URL.Query().Get("mode")
		e.mu.Unlock()
	})
	mux.HandleFunc("/_emu/reset", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.reset()
		e.mu.Unlock()
	})
	mux.HandleFunc("/_emu/stats", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{
			"calls": len(e.arrivals), "arrivals_us": e.arrivals, "keys_seen": e.keysSeen, "by_function": e.byFn, "by_symbol": e.bySymbol})
	})
	log.Fatal(http.ListenAndServe(":9000", mux))
}
