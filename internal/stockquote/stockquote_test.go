package stockquote

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchYahoo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"chart":{"result":[{"meta":{
			"symbol":"INTC","longName":"Intel Corporation","regularMarketPrice":57.55,
			"chartPreviousClose":55.34,"regularMarketDayHigh":57.61,"regularMarketDayLow":54.62,
			"regularMarketVolume":80859825,"regularMarketTime":1796850001,
			"exchangeTimezoneName":"America/New_York"}}],"error":null}}`))
	}))
	defer srv.Close()

	c := &Client{yahooBase: srv.URL, nasdaqBase: srv.URL, http: srv.Client()}
	q, err := c.Fetch(context.Background(), "intc")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if q.Symbol != "INTC" || q.Price != 57.55 || !q.HasChange || q.Change < 2.20 || q.Change > 2.22 {
		t.Fatalf("unexpected quote: %+v", q)
	}
	if q.DayHigh != 57.61 || q.Volume != 80859825 || q.AsOf == "" {
		t.Fatalf("unexpected quote fields: %+v", q)
	}
}

func TestFetchFallsBackToNasdaq(t *testing.T) {
	yahoo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer yahoo.Close()
	nasdaq := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"symbol":"INTC","companyName":"Intel Corporation Common Stock",
			"primaryData":{"lastSalePrice":"$57.49","netChange":"-0.06","percentageChange":"-0.10%",
			"lastTradeTimestamp":"Dec 9, 2026 14:21 ET"}}}`))
	}))
	defer nasdaq.Close()

	c := &Client{yahooBase: yahoo.URL, nasdaqBase: nasdaq.URL, http: yahoo.Client()}
	q, err := c.Fetch(context.Background(), "INTC")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if q.Source != "Nasdaq" || q.Price != 57.49 || q.Change != -0.06 || q.ChangePct != -0.10 {
		t.Fatalf("unexpected quote: %+v", q)
	}
	if q.Name != "Intel Corporation" {
		t.Fatalf("unexpected name: %q", q.Name)
	}
}
