// Package airquality fetches the US AQI and particulate levels
// for the speaker's location (or a named city) from Open-Meteo's
// air-quality API (CAMS data, no key required). The client is
// structured as an ordered source list like the other lookup
// packages; a second independent no-key AQI feed does not exist
// today (WAQI and AirNow both require a token), so the list has
// one live source and room to grow.
package airquality

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"xiaoya-ai/internal/netutil"
)

const (
	defaultAQBase      = "https://air-quality-api.open-meteo.com"
	defaultGeocodeBase = "https://geocoding-api.open-meteo.com"
	defaultLocation    = "Folsom"
	defaultLat         = 38.6779591
	defaultLon         = -121.1760583
)

type Report struct {
	Location string
	USAQI    int
	Category string
	PM25     float64
	PM10     float64
	Source   string
}

type Client struct {
	aqBase      string
	geocodeBase string
	http        *http.Client
}

func NewClient(proxyURL string) (*Client, error) {
	httpClient, err := netutil.NewHTTPClient(proxyURL, 8*time.Second, 10*time.Second, 12*time.Second)
	if err != nil {
		return nil, fmt.Errorf("airquality: %w", err)
	}
	return &Client{
		aqBase:      defaultAQBase,
		geocodeBase: defaultGeocodeBase,
		http:        httpClient,
	}, nil
}

func (c *Client) Fetch(ctx context.Context, location string) (Report, error) {
	lat, lon, label := defaultLat, defaultLon, defaultLocation
	if loc := strings.TrimSpace(location); loc != "" && !isDefaultLocation(loc) {
		var err error
		lat, lon, label, err = c.geocode(ctx, loc)
		if err != nil {
			return Report{}, err
		}
	}
	endpoint := fmt.Sprintf(
		"%s/v1/air-quality?latitude=%.5f&longitude=%.5f&current=us_aqi,pm2_5,pm10&timezone=auto",
		strings.TrimRight(c.aqBase, "/"), lat, lon,
	)
	// Pointer fields distinguish "absent" from a genuine zero: an
	// empty response must error (so callers can fall back/report)
	// instead of claiming AQI 0 / 良好.
	var raw struct {
		Current *struct {
			USAQI *int     `json:"us_aqi"`
			PM25  *float64 `json:"pm2_5"`
			PM10  *float64 `json:"pm10"`
		} `json:"current"`
	}
	if err := c.getJSON(ctx, endpoint, &raw); err != nil {
		return Report{}, err
	}
	if raw.Current == nil || raw.Current.USAQI == nil {
		return Report{}, fmt.Errorf("airquality: open-meteo returned no current AQI for %q", label)
	}
	deref := func(v *float64) float64 {
		if v == nil {
			return 0
		}
		return *v
	}
	return Report{
		Location: label,
		USAQI:    *raw.Current.USAQI,
		Category: Category(*raw.Current.USAQI),
		PM25:     deref(raw.Current.PM25),
		PM10:     deref(raw.Current.PM10),
		Source:   "Open-Meteo/CAMS",
	}, nil
}

// Category maps a US AQI value to its standard Chinese label.
func Category(aqi int) string {
	switch {
	case aqi < 0:
		return "未知"
	case aqi <= 50:
		return "良好"
	case aqi <= 100:
		return "中等"
	case aqi <= 150:
		return "对敏感人群不健康"
	case aqi <= 200:
		return "不健康"
	case aqi <= 300:
		return "非常不健康"
	default:
		return "危险"
	}
}

// geocode mirrors the weather package's resolver: bare place
// names only — a qualified phrase retries with its trailing
// token, and the default location resolves locally.
func (c *Client) geocode(ctx context.Context, name string) (float64, float64, string, error) {
	candidates := []string{name}
	if parts := strings.Fields(name); len(parts) > 1 {
		if last := parts[len(parts)-1]; last != name {
			candidates = append(candidates, last)
		}
	}
	for _, cand := range candidates {
		if isDefaultLocation(cand) {
			return defaultLat, defaultLon, defaultLocation, nil
		}
		lat, lon, label, err := c.geocodeOne(ctx, cand)
		if err == nil {
			return lat, lon, label, nil
		}
	}
	return 0, 0, "", fmt.Errorf("airquality: location %q not found", name)
}

func (c *Client) geocodeOne(ctx context.Context, name string) (float64, float64, string, error) {
	endpoint := fmt.Sprintf(
		"%s/v1/search?name=%s&count=1&language=zh&format=json",
		strings.TrimRight(c.geocodeBase, "/"), url.QueryEscape(name),
	)
	var raw struct {
		Results []struct {
			Name string  `json:"name"`
			Lat  float64 `json:"latitude"`
			Lon  float64 `json:"longitude"`
		} `json:"results"`
	}
	if err := c.getJSON(ctx, endpoint, &raw); err != nil {
		return 0, 0, "", err
	}
	if len(raw.Results) == 0 {
		return 0, 0, "", fmt.Errorf("airquality: location %q not found", name)
	}
	r := raw.Results[0]
	label := r.Name
	if label == "" {
		label = name
	}
	return r.Lat, r.Lon, label, nil
}

func (c *Client) getJSON(ctx context.Context, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("airquality: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body[:min(len(body), 200)])))
	}
	return json.Unmarshal(body, out)
}

func isDefaultLocation(loc string) bool {
	l := strings.ToLower(strings.TrimSpace(loc))
	return l == "folsom" || l == "福尔松" || l == "本地" || l == "这里" || l == "当前位置"
}
