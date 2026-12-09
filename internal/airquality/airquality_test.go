package airquality

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchDefaultLocation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"current":{"us_aqi":42,"pm2_5":10.2,"pm10":18.5}}`))
	}))
	defer srv.Close()
	c := &Client{aqBase: srv.URL, geocodeBase: srv.URL, http: srv.Client()}
	rep, err := c.Fetch(context.Background(), "")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if rep.Location != "Folsom" || rep.USAQI != 42 || rep.Category != "良好" || rep.PM25 != 10.2 {
		t.Fatalf("unexpected report: %+v", rep)
	}
}

func TestCategory(t *testing.T) {
	if Category(91) != "中等" || Category(160) != "不健康" || Category(320) != "危险" {
		t.Fatal("category mapping wrong")
	}
}
