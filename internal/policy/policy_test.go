package policy

import (
	"net/url"
	"testing"
	"time"
)

func TestKey(t *testing.T) {
	k1, _, fn := Key(url.Values{"function": {"global_quote"}, "symbol": {"ibm"}, "apikey": {"X"}})
	k2, _, _ := Key(url.Values{"symbol": {"IBM"}, "function": {"GLOBAL_QUOTE"}, "ApiKey": {"Y"}})
	if k1 != k2 || fn != "GLOBAL_QUOTE" {
		t.Fatalf("keys differ: %q %q", k1, k2)
	}
	if k1 != "function=GLOBAL_QUOTE&symbol=IBM" {
		t.Fatalf("unexpected key %q", k1)
	}
	a, _, _ := Key(url.Values{"function": {"TIME_SERIES_INTRADAY"}, "symbol": {"IBM"}, "interval": {"5min"}})
	b, _, _ := Key(url.Values{"function": {"TIME_SERIES_INTRADAY"}, "symbol": {"IBM"}, "interval": {"15min"}})
	c, _, _ := Key(url.Values{"function": {"TIME_SERIES_INTRADAY"}, "symbol": {"IBM"}, "interval": {"5min"}, "datatype": {"csv"}})
	if a == b || a == c {
		t.Fatal("interval and datatype must change the key")
	}
	if _, _, fn := Key(url.Values{"symbol": {"IBM"}}); fn != "" {
		t.Fatal("missing function must give empty fn")
	}
}

func TestTTL(t *testing.T) {
	cases := map[string]Class{
		"GLOBAL_QUOTE": Quote, "TIME_SERIES_INTRADAY": Quote, "REALTIME_BULK_QUOTES": Quote,
		"TIME_SERIES_DAILY": Series, "TIME_SERIES_DAILY_ADJUSTED": Series, "FX_DAILY": Series,
		"DIGITAL_CURRENCY_DAILY": Series, "SMA": Series, "RSI": Series,
		"OVERVIEW": Fundamental, "INCOME_STATEMENT": Fundamental, "SYMBOL_SEARCH": Fundamental,
		"REAL_GDP": Economic, "WTI": Economic, "SOMETHING_NEW": Other,
	}
	for fn, want := range cases {
		if got := ClassOf(fn); got != want {
			t.Errorf("%s: got %s want %s", fn, got, want)
		}
	}
	if TTL("GLOBAL_QUOTE", nil) != time.Minute || TTL("SOMETHING_NEW", nil) != 5*time.Minute {
		t.Fatal("default ttl")
	}
	ov := map[string]time.Duration{"QUOTE": time.Second, "GLOBAL_QUOTE": time.Hour}
	if TTL("GLOBAL_QUOTE", ov) != time.Hour || TTL("CURRENCY_EXCHANGE_RATE", ov) != time.Second {
		t.Fatal("overrides: function beats class")
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		body string
		want Verdict
	}{
		{`{"Global Quote":{"01. symbol":"IBM"}}`, OK},
		{`{"Meta Data":{"Note":"nested words are fine","Information":"x"},"Time Series (Daily)":{}}`, OK},
		{`{"Error Message":"Invalid API call."}`, Error},
		{`{"Note":"Thank you for using Alpha Vantage! 5 calls per minute"}`, RateLimit},
		{`{"Information":"Thank you for using Alpha Vantage! Our standard API rate limit is 25 requests per day."}`, RateLimit},
		{`{"Information":"The **demo** API key is for demo purposes only."}`, Error},
		{"timestamp,open,close\n2025-01-02,1,2\n", OK},
		{`[1,2]`, OK},
		{``, Invalid}, {"  \n", Invalid}, {`{"a":`, Invalid}, {`<html>502</html>`, Invalid},
	}
	for _, c := range cases {
		if got := Classify([]byte(c.body)); got != c.want {
			t.Errorf("%q: got %v want %v", c.body, got, c.want)
		}
	}
}
