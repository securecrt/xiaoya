// Package weather queries Open-Meteo for current conditions and a 3-day forecast.
// No API key is required; TLS uses the embedded Mozilla CA bundle so it works
// on minimal embedded Linux systems without /etc/ssl/certs.
package weather

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"
	"xiaoya-ai/internal/certs"
)

const (
	defaultGeocodeBase  = "https://geocoding-api.open-meteo.com"
	defaultForecastBase = "https://api.open-meteo.com"

	defaultLocation = "Folsom"
	defaultLat      = 38.6779591
	defaultLon      = -121.1760583
)

type DayForecast struct {
	Date           string `json:"date"`
	Condition      string `json:"condition"`
	TempMaxC       int    `json:"temp_max_c"`
	TempMinC       int    `json:"temp_min_c"`
	TempMaxF       int    `json:"temp_max_f"`
	TempMinF       int    `json:"temp_min_f"`
	PrecipProbMax  int    `json:"precip_prob_max_pct"`
}

type Report struct {
	Location    string        `json:"location"`
	Condition   string        `json:"condition"`
	TempC       int           `json:"temp_c"`
	TempF       int           `json:"temp_f"`
	FeelsLikeC  int           `json:"feels_like_c"`
	FeelsLikeF  int           `json:"feels_like_f"`
	HumidityPct int           `json:"humidity_pct"`
	WindKmh     int           `json:"wind_kmh"`
	Days        []DayForecast `json:"days"`
}

type Client struct {
	geocodeBase  string
	forecastBase string
	http         *http.Client
}

func NewClient(proxyURL string) *Client {
	transport := &http.Transport{
		DialContext: (&net.Dialer{Timeout: 8 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
		TLSClientConfig: &tls.Config{
			RootCAs:    certs.RootCAs(),
			MinVersion: tls.VersionTLS12,
		},
		ResponseHeaderTimeout: 10 * time.Second,
	}
	applyProxy(transport, proxyURL)
	return &Client{
		geocodeBase:  defaultGeocodeBase,
		forecastBase: defaultForecastBase,
		http:         &http.Client{Transport: transport, Timeout: 12 * time.Second},
	}
}

func applyProxy(t *http.Transport, proxyURL string) {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return
	}
	u, err := url.Parse(proxyURL)
	if err != nil {
		return
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		t.Proxy = http.ProxyURL(u)
	case "socks5", "socks5h":
		var auth *proxy.Auth
		if u.User != nil {
			pw, _ := u.User.Password()
			auth = &proxy.Auth{User: u.User.Username(), Password: pw}
		}
		sd, err := proxy.SOCKS5("tcp", u.Host, auth, proxy.Direct)
		if err != nil {
			return
		}
		t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if cd, ok := sd.(proxy.ContextDialer); ok {
				return cd.DialContext(ctx, network, addr)
			}
			return sd.Dial(network, addr)
		}
	}
}

func (c *Client) Fetch(ctx context.Context, location string) (Report, error) {
	loc := strings.TrimSpace(location)
	lat, lon, label := defaultLat, defaultLon, defaultLocation
	if loc != "" && !isDefaultLocation(loc) {
		var err error
		lat, lon, label, err = c.geocode(ctx, loc)
		if err != nil {
			return Report{}, err
		}
	}

	endpoint := fmt.Sprintf(
		"%s/v1/forecast?latitude=%.5f&longitude=%.5f&current=temperature_2m,apparent_temperature,relative_humidity_2m,weather_code,wind_speed_10m&daily=weather_code,temperature_2m_max,temperature_2m_min,precipitation_probability_max&timezone=auto&forecast_days=3",
		c.forecastBase, lat, lon,
	)
	var raw struct {
		Current struct {
			Temp       float64 `json:"temperature_2m"`
			FeelsLike  float64 `json:"apparent_temperature"`
			Humidity   int     `json:"relative_humidity_2m"`
			Code       int     `json:"weather_code"`
			WindSpeed  float64 `json:"wind_speed_10m"`
		} `json:"current"`
		Daily struct {
			Time       []string  `json:"time"`
			Code       []int     `json:"weather_code"`
			TempMax    []float64 `json:"temperature_2m_max"`
			TempMin    []float64 `json:"temperature_2m_min"`
			PrecipProb []int     `json:"precipitation_probability_max"`
		} `json:"daily"`
	}
	if err := c.getJSON(ctx, endpoint, &raw); err != nil {
		return Report{}, err
	}

	rep := Report{
		Location:    label,
		Condition:   wmoDescription(raw.Current.Code),
		TempC:       int(math.Round(raw.Current.Temp)),
		TempF:       cToF(raw.Current.Temp),
		FeelsLikeC:  int(math.Round(raw.Current.FeelsLike)),
		FeelsLikeF:  cToF(raw.Current.FeelsLike),
		HumidityPct: raw.Current.Humidity,
		WindKmh:     int(math.Round(raw.Current.WindSpeed)),
	}
	for i := 0; i < len(raw.Daily.Time); i++ {
		df := DayForecast{Date: raw.Daily.Time[i]}
		if i < len(raw.Daily.Code) {
			df.Condition = wmoDescription(raw.Daily.Code[i])
		}
		if i < len(raw.Daily.TempMax) {
			df.TempMaxC = int(math.Round(raw.Daily.TempMax[i]))
			df.TempMaxF = cToF(raw.Daily.TempMax[i])
		}
		if i < len(raw.Daily.TempMin) {
			df.TempMinC = int(math.Round(raw.Daily.TempMin[i]))
			df.TempMinF = cToF(raw.Daily.TempMin[i])
		}
		if i < len(raw.Daily.PrecipProb) {
			df.PrecipProbMax = raw.Daily.PrecipProb[i]
		}
		rep.Days = append(rep.Days, df)
	}
	return rep, nil
}

func (c *Client) geocode(ctx context.Context, name string) (float64, float64, string, error) {
	endpoint := fmt.Sprintf(
		"%s/v1/search?name=%s&count=1&language=zh&format=json",
		c.geocodeBase, url.QueryEscape(name),
	)
	var raw struct {
		Results []struct {
			Name    string  `json:"name"`
			Country string  `json:"country"`
			Lat     float64 `json:"latitude"`
			Lon     float64 `json:"longitude"`
		} `json:"results"`
	}
	if err := c.getJSON(ctx, endpoint, &raw); err != nil {
		return 0, 0, "", err
	}
	if len(raw.Results) == 0 {
		return 0, 0, "", fmt.Errorf("weather: location %q not found", name)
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
		return fmt.Errorf("weather: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return json.Unmarshal(body, out)
}

func isDefaultLocation(loc string) bool {
	l := strings.ToLower(strings.TrimSpace(loc))
	return l == "folsom" || l == "福尔松" || l == "本地" || l == "这里" || l == "当前位置"
}

func cToF(c float64) int {
	return int(math.Round(c*9.0/5.0 + 32.0))
}

func wmoDescription(code int) string {
	switch code {
	case 0:
		return "晴朗"
	case 1:
		return "大部晴朗"
	case 2:
		return "多云"
	case 3:
		return "阴天"
	case 45, 48:
		return "有雾"
	case 51, 53, 55:
		return "毛毛雨"
	case 56, 57:
		return "冻毛毛雨"
	case 61:
		return "小雨"
	case 63:
		return "中雨"
	case 65:
		return "大雨"
	case 66, 67:
		return "冻雨"
	case 71:
		return "小雪"
	case 73:
		return "中雪"
	case 75:
		return "大雪"
	case 77:
		return "冰粒"
	case 80, 81, 82:
		return "阵雨"
	case 85, 86:
		return "阵雪"
	case 95:
		return "雷阵雨"
	case 96, 99:
		return "雷暴伴冰雹"
	default:
		return "多云"
	}
}
