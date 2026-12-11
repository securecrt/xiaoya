// Package forex fetches currency exchange rates from multiple
// independent no-key sources, tried in order: Frankfurter
// (European Central Bank reference rates) first, then the
// exchangerate-api free endpoint. Rates are daily reference
// rates, labelled with their date.
package forex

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
	defaultFrankfurterBase = "https://api.frankfurter.dev"
	defaultErAPIBase       = "https://open.er-api.com"
)

type Rate struct {
	From   string
	To     string
	Rate   float64
	Date   string
	Source string
}

type Client struct {
	frankfurterBase string
	erAPIBase       string
	http            *http.Client
}

func NewClient(proxyURL string) (*Client, error) {
	httpClient, err := netutil.NewHTTPClient(proxyURL, 8*time.Second, 10*time.Second, 12*time.Second)
	if err != nil {
		return nil, fmt.Errorf("forex: %w", err)
	}
	return &Client{
		frankfurterBase: defaultFrankfurterBase,
		erAPIBase:       defaultErAPIBase,
		http:            httpClient,
	}, nil
}

// Fetch returns the from→to rate from the first source that
// answers; only when every source fails does it error.
func (c *Client) Fetch(ctx context.Context, from, to string) (Rate, error) {
	from = strings.ToUpper(strings.TrimSpace(from))
	to = strings.ToUpper(strings.TrimSpace(to))
	validCode := func(code string) bool {
		if len(code) != 3 {
			return false
		}
		for i := 0; i < len(code); i++ {
			if code[i] < 'A' || code[i] > 'Z' {
				return false
			}
		}
		return true
	}
	if !validCode(from) || !validCode(to) {
		return Rate{}, fmt.Errorf("forex: currency codes must be 3 letters A-Z, got %q -> %q", from, to)
	}
	if from == to {
		return Rate{From: from, To: to, Rate: 1, Source: "—"}, nil
	}
	r, err := c.fetchFrankfurter(ctx, from, to)
	if err == nil {
		return r, nil
	}
	r2, err2 := c.fetchErAPI(ctx, from, to)
	if err2 == nil {
		return r2, nil
	}
	return Rate{}, fmt.Errorf("forex: all sources failed for %s->%s (frankfurter: %v; er-api: %v)", from, to, err, err2)
}

func (c *Client) fetchFrankfurter(ctx context.Context, from, to string) (Rate, error) {
	endpoint := fmt.Sprintf("%s/v1/latest?from=%s&to=%s", strings.TrimRight(c.frankfurterBase, "/"), url.QueryEscape(from), url.QueryEscape(to))
	var raw struct {
		Date  string             `json:"date"`
		Rates map[string]float64 `json:"rates"`
	}
	if err := c.getJSON(ctx, endpoint, &raw); err != nil {
		return Rate{}, err
	}
	rate, ok := raw.Rates[to]
	if !ok || rate <= 0 {
		return Rate{}, fmt.Errorf("forex: frankfurter has no %s->%s rate", from, to)
	}
	return Rate{From: from, To: to, Rate: rate, Date: raw.Date, Source: "欧洲央行参考汇率"}, nil
}

func (c *Client) fetchErAPI(ctx context.Context, from, to string) (Rate, error) {
	endpoint := fmt.Sprintf("%s/v6/latest/%s", strings.TrimRight(c.erAPIBase, "/"), url.PathEscape(from))
	var raw struct {
		Result  string             `json:"result"`
		Rates   map[string]float64 `json:"rates"`
		Updated string             `json:"time_last_update_utc"`
	}
	if err := c.getJSON(ctx, endpoint, &raw); err != nil {
		return Rate{}, err
	}
	if raw.Result != "success" {
		return Rate{}, fmt.Errorf("forex: er-api result %q", raw.Result)
	}
	rate, ok := raw.Rates[to]
	if !ok || rate <= 0 {
		return Rate{}, fmt.Errorf("forex: er-api has no %s->%s rate", from, to)
	}
	date := raw.Updated
	if t, err := time.Parse(time.RFC1123, raw.Updated); err == nil {
		date = t.Format("2006-01-02")
	}
	return Rate{From: from, To: to, Rate: rate, Date: date, Source: "exchangerate-api"}, nil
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
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("forex: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body[:min(len(body), 200)])))
	}
	return json.Unmarshal(body, out)
}
