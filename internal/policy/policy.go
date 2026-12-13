// Package policy holds the rules that depend on Alpha Vantage itself: how a
// request maps to a cache key, how long an answer may be cached, and whether a
// response body is a real answer or one of the API's in-band error messages.
package policy

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Class groups functions that share a cache lifetime.
type Class string

const (
	Quote       Class = "QUOTE"
	Series      Class = "SERIES"
	Fundamental Class = "FUNDAMENTAL"
	Economic    Class = "ECONOMIC"
	Other       Class = "DEFAULT"
)

// DefaultTTL are the lifetimes used when the configuration does not override them.
var DefaultTTL = map[string]time.Duration{
	string(Quote):       time.Minute,
	string(Series):      time.Hour,
	string(Fundamental): 24 * time.Hour,
	string(Economic):    24 * time.Hour,
	string(Other):       5 * time.Minute,
}

func set(names string) map[string]bool {
	m := map[string]bool{}
	for _, n := range strings.Fields(names) {
		m[n] = true
	}
	return m
}

var (
	quoteFns = set(`GLOBAL_QUOTE CURRENCY_EXCHANGE_RATE TIME_SERIES_INTRADAY FX_INTRADAY
		DIGITAL_CURRENCY_INTRADAY CRYPTO_INTRADAY MARKET_STATUS NEWS_SENTIMENT TOP_GAINERS_LOSERS`)
	fundamentalFns = set(`OVERVIEW ETF_PROFILE INCOME_STATEMENT BALANCE_SHEET CASH_FLOW EARNINGS
		EARNINGS_ESTIMATES DIVIDENDS SPLITS SHARES_OUTSTANDING LISTING_STATUS EARNINGS_CALENDAR
		IPO_CALENDAR SYMBOL_SEARCH INSIDER_TRANSACTIONS EARNINGS_CALL_TRANSCRIPT`)
	economicFns = set(`REAL_GDP REAL_GDP_PER_CAPITA TREASURY_YIELD FEDERAL_FUNDS_RATE CPI INFLATION
		RETAIL_SALES DURABLES UNEMPLOYMENT NONFARM_PAYROLL WTI BRENT NATURAL_GAS COPPER ALUMINUM WHEAT
		CORN COTTON SUGAR COFFEE ALL_COMMODITIES GOLD_SILVER_SPOT GOLD_SILVER_HISTORY`)
	indicatorFns = set(`SMA EMA WMA DEMA TEMA TRIMA KAMA MAMA VWAP T3 MACD MACDEXT STOCH STOCHF RSI
		STOCHRSI WILLR ADX ADXR APO PPO MOM BOP CCI CMO ROC ROCR AROON AROONOSC MFI TRIX ULTOSC DX
		MINUS_DI PLUS_DI MINUS_DM PLUS_DM BBANDS MIDPOINT MIDPRICE SAR TRANGE ATR NATR AD ADOSC OBV
		HT_TRENDLINE HT_SINE HT_TRENDMODE HT_DCPERIOD HT_DCPHASE HT_PHASOR`)
)

// ClassOf returns the cache class of an upper-case function name.
func ClassOf(fn string) Class {
	switch {
	case quoteFns[fn], strings.HasPrefix(fn, "REALTIME_"):
		return Quote
	case fundamentalFns[fn]:
		return Fundamental
	case economicFns[fn]:
		return Economic
	case indicatorFns[fn], strings.HasPrefix(fn, "TIME_SERIES_"), strings.HasPrefix(fn, "FX_"),
		strings.HasPrefix(fn, "DIGITAL_CURRENCY_"), strings.HasPrefix(fn, "HISTORICAL_"),
		strings.HasPrefix(fn, "ANALYTICS_"):
		return Series
	}
	return Other
}

// TTL resolves the lifetime of a function: a per-function override first, then
// the class override, then the built-in default. Keys of overrides are upper case.
func TTL(fn string, overrides map[string]time.Duration) time.Duration {
	if d, ok := overrides[fn]; ok {
		return d
	}
	c := string(ClassOf(fn))
	if d, ok := overrides[c]; ok {
		return d
	}
	return DefaultTTL[c]
}

// outputSizeFns accept outputsize=compact|full; compact (the default) is the latest 100 points.
var outputSizeFns = set(`TIME_SERIES_INTRADAY TIME_SERIES_DAILY TIME_SERIES_DAILY_ADJUSTED FX_DAILY FX_INTRADAY`)

var upperParams = map[string]bool{"symbol": true, "from_symbol": true, "to_symbol": true, "symbols": true, "market": true}

// Key builds the cache key and the normalised parameters to send upstream.
// The apikey is dropped. It returns an empty function when the request has none.
func Key(q url.Values) (key string, norm url.Values, fn string) {
	norm = url.Values{}
	for name, vals := range q {
		if strings.EqualFold(name, "apikey") {
			continue
		}
		for _, v := range vals {
			v = strings.TrimSpace(v)
			switch {
			case name == "function":
				v = strings.ToUpper(v)
			case upperParams[name]:
				v = strings.ToUpper(v)
			}
			norm.Add(name, v)
		}
	}
	fn = norm.Get("function")
	// Defaults that upstream applies anyway, so that spelling them out hits the same entry.
	if v := strings.ToLower(norm.Get("datatype")); v == "json" {
		norm.Del("datatype")
	} else if v != "" {
		norm.Set("datatype", v)
	}
	if outputSizeFns[fn] {
		if v := strings.ToLower(norm.Get("outputsize")); v == "" {
			norm.Set("outputsize", "compact")
		} else {
			norm.Set("outputsize", v)
		}
	}
	return norm.Encode(), norm, fn
}

// Forever is the lifetime of an entry that can never change.
const Forever = 50 * 365 * 24 * time.Hour

// Immutable reports whether the answer is about a period that has ended, so the
// cached copy never needs refreshing: a past month of intraday data, a past day of
// historical options, or the transcript of a quarter that ended long ago.
// One caveat: split-adjusted intraday data would change after a later split;
// X-Cache-Control: no-cache refreshes such an entry.
func Immutable(fn string, q url.Values, now time.Time) bool {
	now = now.UTC()
	switch fn {
	case "TIME_SERIES_INTRADAY":
		if m, err := time.Parse("2006-01", q.Get("month")); err == nil {
			return m.Before(time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC))
		}
	case "HISTORICAL_OPTIONS":
		if d, err := time.Parse("2006-01-02", q.Get("date")); err == nil {
			return d.Before(time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC))
		}
	case "EARNINGS_CALL_TRANSCRIPT":
		qs := q.Get("quarter")
		if len(qs) == 6 && qs[4] == 'Q' && qs[5] >= '1' && qs[5] <= '4' {
			if y, err := strconv.Atoi(qs[:4]); err == nil {
				end := time.Date(y, time.Month(int(qs[5]-'0')*3+1), 1, 0, 0, 0, 0, time.UTC) // first day after the quarter
				return now.After(end.AddDate(0, 0, 120))                                     // transcripts appear weeks later
			}
		}
	}
	return false
}

// Verdict says what a response body is.
type Verdict int

const (
	OK        Verdict = iota // a real answer: cacheable
	Error                    // "Error Message", or an "Information" that is not about limits
	RateLimit                // "Note", or "Information" about limits or quota
	Invalid                  // empty, HTML, or malformed JSON
)

func (v Verdict) String() string {
	return [...]string{"ok", "error", "rate_limit", "invalid"}[v]
}

var limitWords = []string{"rate limit", "requests per", "call frequency", "premium", "api call", "daily"}

// Classify inspects a 200 response body. Alpha Vantage reports errors and
// throttling inside a 200 response as a JSON object with one of three keys.
func Classify(body []byte) Verdict {
	b := bytes.TrimSpace(body)
	if len(b) == 0 {
		return Invalid
	}
	switch b[0] {
	case '{':
		var m map[string]json.RawMessage
		if json.Unmarshal(b, &m) != nil {
			return Invalid
		}
		if _, ok := m["Error Message"]; ok {
			return Error
		}
		if _, ok := m["Note"]; ok {
			return RateLimit
		}
		if raw, ok := m["Information"]; ok {
			var s string
			_ = json.Unmarshal(raw, &s)
			s = strings.ToLower(s)
			for _, w := range limitWords {
				if strings.Contains(s, w) {
					return RateLimit
				}
			}
			return Error
		}
		return OK
	case '[':
		if json.Valid(b) {
			return OK
		}
		return Invalid
	case '<':
		return Invalid
	}
	return OK // CSV
}
