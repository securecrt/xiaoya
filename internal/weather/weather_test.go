package weather

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchDefaultLocationAndForecast(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"current": {
				"temperature_2m": 16.4,
				"apparent_temperature": 15.8,
				"relative_humidity_2m": 48,
				"weather_code": 0,
				"wind_speed_10m": 8.2
			},
			"daily": {
				"time": ["2026-12-08", "2026-12-09", "2026-12-10"],
				"weather_code": [0, 2, 61],
				"temperature_2m_max": [18.1, 17.0, 14.2],
				"temperature_2m_min": [7.2, 6.5, 8.0],
				"precipitation_probability_max": [0, 15, 70]
			}
		}`))
	}))
	defer srv.Close()

	c := &Client{geocodeBase: srv.URL, forecastBase: srv.URL, http: srv.Client()}
	rep, err := c.Fetch(context.Background(), "")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if rep.Location != "Folsom" || rep.Condition != "晴朗" || rep.TempC != 16 || rep.TempF != 62 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if len(rep.Days) != 3 || rep.Days[2].Condition != "小雨" || rep.Days[2].PrecipProbMax != 70 {
		t.Fatalf("unexpected forecast days: %+v", rep.Days)
	}
}

func TestFetchGeocodedCity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/search" {
			_, _ = w.Write([]byte(`{"results":[{"name":"旧金山","latitude":37.77,"longitude":-122.42}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"current":{"temperature_2m":14.0,"apparent_temperature":13.0,"relative_humidity_2m":70,"weather_code":2,"wind_speed_10m":15.0}}`))
	}))
	defer srv.Close()

	c := &Client{geocodeBase: srv.URL, forecastBase: srv.URL, http: srv.Client()}
	rep, err := c.Fetch(context.Background(), "San Francisco")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if rep.Location != "旧金山" || rep.Condition != "多云" || rep.TempC != 14 {
		t.Fatalf("unexpected report: %+v", rep)
	}
}
