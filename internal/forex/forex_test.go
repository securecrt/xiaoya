package forex

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchFrankfurter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"amount":1.0,"base":"USD","date":"2026-12-09","rates":{"CNY":6.6744}}`))
	}))
	defer srv.Close()
	c := &Client{frankfurterBase: srv.URL, erAPIBase: srv.URL, http: srv.Client()}
	r, err := c.Fetch(context.Background(), "usd", "cny")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if math.Abs(r.Rate-6.6744) > 1e-9 || r.Date != "2026-12-09" {
		t.Fatalf("unexpected rate: %+v", r)
	}
}

func TestFetchFallsBackToErAPI(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"result":"success","time_last_update_utc":"Wed, 09 Dec 2026 00:02:31 +0000","rates":{"CNY":6.681}}`))
	}))
	defer good.Close()
	c := &Client{frankfurterBase: bad.URL, erAPIBase: good.URL, http: good.Client()}
	r, err := c.Fetch(context.Background(), "USD", "CNY")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if math.Abs(r.Rate-6.681) > 1e-9 || r.Date != "2026-12-09" || r.Source != "exchangerate-api" {
		t.Fatalf("unexpected rate: %+v", r)
	}
}
