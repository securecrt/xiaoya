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

func TestFetchFallsBackToSecondSource(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/search" {
			_, _ = w.Write([]byte(`{"results":[]}`))
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer primary.Close()
	wttr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"current_condition": [{"temp_C": "9", "FeelsLikeC": "7", "humidity": "65", "weatherCode": "113", "windspeedKmph": "12", "weatherDesc": [{"value": "Sunny"}]}],
			"nearest_area": [{"areaName": [{"value": "Folsom"}]}],
			"weather": [
				{"date": "2026-12-09", "maxtempC": "16", "mintempC": "5", "hourly": [{"chanceofrain": "0", "weatherCode": "113", "weatherDesc": [{"value": "Sunny"}]}, {"chanceofrain": "20", "weatherCode": "116", "weatherDesc": [{"value": "Partly cloudy"}]}]},
				{"date": "2026-12-10", "maxtempC": "14", "mintempC": "4", "hourly": [{"chanceofrain": "80", "weatherCode": "296", "weatherDesc": [{"value": "Light rain"}]}]}
			]
		}`))
	}))
	defer wttr.Close()

	c := &Client{geocodeBase: primary.URL, forecastBase: primary.URL, wttrBase: wttr.URL, http: primary.Client()}
	rep, err := c.Fetch(context.Background(), "美国加州 Folsom")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if rep.Location != "Folsom" || rep.Condition != "晴朗" || rep.TempC != 9 || rep.HumidityPct != 65 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if len(rep.Days) != 2 || rep.Days[0].PrecipProbMax != 20 || rep.Days[1].Condition != "小雨" || rep.Days[1].PrecipProbMax != 80 {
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
