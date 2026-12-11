// Package weather queries current conditions and a 3-day forecast
// from multiple independent sources, tried in order: Open-Meteo
// (geocoding + forecast) first, then wttr.in (which resolves place
// names itself). No single source's outage, geocoding miss, or
// schema change can silence the weather tool. No API key is
// required for either; TLS uses the embedded Mozilla CA bundle so
// it works on minimal embedded Linux systems without /etc/ssl/certs.
package weather

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"xiaoya-ai/internal/netutil"
)

const (
	defaultGeocodeBase  = "https://geocoding-api.open-meteo.com"
	defaultForecastBase = "https://api.open-meteo.com"
	defaultWttrBase     = "https://wttr.in"

	defaultLocation = "Folsom"
	defaultLat      = 38.6779591
	defaultLon      = -121.1760583
)

var errLocationNotFound = errors.New("weather: location not found")

type DayForecast struct {
	Date          string `json:"date"`
	Condition     string `json:"condition"`
	TempMaxC      int    `json:"temp_max_c"`
	TempMinC      int    `json:"temp_min_c"`
	TempMaxF      int    `json:"temp_max_f"`
	TempMinF      int    `json:"temp_min_f"`
	PrecipProbMax int    `json:"precip_prob_max_pct"`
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
	wttrBase     string
	http         *http.Client
}

func NewClient(proxyURL string) (*Client, error) {
	httpClient, err := netutil.NewHTTPClient(proxyURL, 8*time.Second, 10*time.Second, 12*time.Second)
	if err != nil {
		return nil, fmt.Errorf("weather: %w", err)
	}
	return &Client{
		geocodeBase:  defaultGeocodeBase,
		forecastBase: defaultForecastBase,
		wttrBase:     defaultWttrBase,
		http:         httpClient,
	}, nil
}

// Fetch tries each weather source in order and returns the first
// complete report; only when every source fails does it error.
func (c *Client) Fetch(ctx context.Context, location string) (Report, error) {
	rep, err := c.fetchOpenMeteo(ctx, location)
	if err == nil {
		return rep, nil
	}
	rep2, err2 := c.fetchWttr(ctx, location)
	if err2 == nil {
		return rep2, nil
	}
	return Report{}, fmt.Errorf("weather: all sources failed (open-meteo: %v; wttr.in: %v)", err, err2)
}

func (c *Client) fetchOpenMeteo(ctx context.Context, location string) (Report, error) {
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
	// Pointer fields distinguish "absent" from a genuine zero
	// reading: an empty/partial response must fail over to the
	// next source instead of reporting 0°C and a guessed condition.
	var raw struct {
		Current *struct {
			Temp      *float64 `json:"temperature_2m"`
			FeelsLike *float64 `json:"apparent_temperature"`
			Humidity  *int     `json:"relative_humidity_2m"`
			Code      *int     `json:"weather_code"`
			WindSpeed *float64 `json:"wind_speed_10m"`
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
	if raw.Current == nil || raw.Current.Temp == nil || raw.Current.Code == nil {
		return Report{}, fmt.Errorf("weather: open-meteo returned no current conditions for %q", label)
	}
	derefF := func(v *float64) float64 {
		if v == nil {
			return 0
		}
		return *v
	}
	derefI := func(v *int) int {
		if v == nil {
			return 0
		}
		return *v
	}
	feels := derefF(raw.Current.FeelsLike)
	if raw.Current.FeelsLike == nil {
		feels = *raw.Current.Temp
	}
	rep := Report{
		Location:    label,
		Condition:   wmoDescription(*raw.Current.Code),
		TempC:       int(math.Round(*raw.Current.Temp)),
		TempF:       cToF(*raw.Current.Temp),
		FeelsLikeC:  int(math.Round(feels)),
		FeelsLikeF:  cToF(feels),
		HumidityPct: derefI(raw.Current.Humidity),
		WindKmh:     int(math.Round(derefF(raw.Current.WindSpeed))),
	}
	for i := 0; i < len(raw.Daily.Time); i++ {
		df := DayForecast{Date: raw.Daily.Time[i], Condition: "未知"}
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

// fetchWttr is the second source: wttr.in resolves place names
// itself and returns current conditions plus a daily forecast in
// one call, so it covers both geocoding misses and forecast
// outages on the primary source.
func (c *Client) fetchWttr(ctx context.Context, location string) (Report, error) {
	query := strings.TrimSpace(location)
	if query == "" || isDefaultLocation(query) {
		query = defaultLocation
	}
	endpoint := fmt.Sprintf("%s/%s?format=j1", strings.TrimRight(c.wttrBase, "/"), url.PathEscape(query))
	var raw struct {
		Current []struct {
			TempC    string `json:"temp_C"`
			FeelsC   string `json:"FeelsLikeC"`
			Humidity string `json:"humidity"`
			Code     string `json:"weatherCode"`
			WindKmph string `json:"windspeedKmph"`
			Desc     []struct {
				Value string `json:"value"`
			} `json:"weatherDesc"`
		} `json:"current_condition"`
		Nearest []struct {
			AreaName []struct {
				Value string `json:"value"`
			} `json:"areaName"`
		} `json:"nearest_area"`
		Days []struct {
			Date   string `json:"date"`
			MaxC   string `json:"maxtempC"`
			MinC   string `json:"mintempC"`
			Hourly []struct {
				ChanceRain string `json:"chanceofrain"`
				Code       string `json:"weatherCode"`
				Desc       []struct {
					Value string `json:"value"`
				} `json:"weatherDesc"`
			} `json:"hourly"`
		} `json:"weather"`
	}
	if err := c.getJSON(ctx, endpoint, &raw); err != nil {
		return Report{}, err
	}
	if len(raw.Current) == 0 || strings.TrimSpace(raw.Current[0].TempC) == "" {
		return Report{}, fmt.Errorf("weather: wttr.in returned no current conditions for %q", query)
	}
	atoi := func(s string) int {
		n, _ := strconv.Atoi(strings.TrimSpace(s))
		return n
	}
	descOf := func(code string, desc []struct {
		Value string `json:"value"`
	}) string {
		fallback := ""
		if len(desc) > 0 {
			fallback = desc[0].Value
		}
		return wwoDescription(code, fallback)
	}
	cur := raw.Current[0]
	label := query
	if len(raw.Nearest) > 0 && len(raw.Nearest[0].AreaName) > 0 && raw.Nearest[0].AreaName[0].Value != "" {
		label = raw.Nearest[0].AreaName[0].Value
	}
	tempC := atoi(cur.TempC)
	feelsC := atoi(cur.FeelsC)
	rep := Report{
		Location:    label,
		Condition:   descOf(cur.Code, cur.Desc),
		TempC:       tempC,
		TempF:       cToF(float64(tempC)),
		FeelsLikeC:  feelsC,
		FeelsLikeF:  cToF(float64(feelsC)),
		HumidityPct: atoi(cur.Humidity),
		WindKmh:     atoi(cur.WindKmph),
	}
	for _, d := range raw.Days {
		df := DayForecast{
			Date:     d.Date,
			TempMaxC: atoi(d.MaxC),
			TempMinC: atoi(d.MinC),
			TempMaxF: cToF(float64(atoi(d.MaxC))),
			TempMinF: cToF(float64(atoi(d.MinC))),
		}
		for _, h := range d.Hourly {
			if p := atoi(h.ChanceRain); p > df.PrecipProbMax {
				df.PrecipProbMax = p
			}
		}
		if len(d.Hourly) > 0 {
			mid := d.Hourly[len(d.Hourly)/2]
			df.Condition = descOf(mid.Code, mid.Desc)
		}
		rep.Days = append(rep.Days, df)
	}
	return rep, nil
}

// wwoDescription maps wttr.in (World Weather Online) condition
// codes onto the same Chinese vocabulary the primary source
// produces; unmapped codes fall back to the source's own text.
func wwoDescription(code, fallback string) string {
	switch strings.TrimSpace(code) {
	case "113":
		return "晴朗"
	case "116", "119":
		return "多云"
	case "122":
		return "阴天"
	case "143", "248", "260":
		return "有雾"
	case "176", "263", "266", "293", "296", "353":
		return "小雨"
	case "299", "302", "305":
		return "中雨"
	case "308", "356":
		return "大雨"
	case "359":
		return "暴雨"
	case "200", "386", "392":
		return "雷阵雨"
	case "389", "395":
		return "雷暴"
	case "179", "320", "323", "326", "368":
		return "小雪"
	case "329", "332":
		return "中雪"
	case "335", "338", "371":
		return "大雪"
	case "227":
		return "吹雪"
	case "230":
		return "暴风雪"
	case "182", "185", "317", "362", "365":
		return "雨夹雪"
	case "281", "284", "311", "314":
		return "冻雨"
	case "350", "374", "377":
		return "冰雹"
	}
	if fallback != "" {
		return fallback
	}
	return "未知"
}

// geocode resolves a place name to coordinates. Geocoders match
// bare place names, so a qualified phrase ("美国加州 Folsom")
// finds nothing: try the full string first, then the trailing
// token, which is the actual name in such phrases. A candidate
// naming the default location resolves locally without a lookup.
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
		if !errors.Is(err, errLocationNotFound) {
			return 0, 0, "", err // a real failure (network/HTTP) is not a miss; surface it
		}
	}
	return 0, 0, "", fmt.Errorf("%w: %q", errLocationNotFound, name)
}

func (c *Client) geocodeOne(ctx context.Context, name string) (float64, float64, string, error) {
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
		return 0, 0, "", fmt.Errorf("%w: %q", errLocationNotFound, name)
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
		return "未知"
	}
}
