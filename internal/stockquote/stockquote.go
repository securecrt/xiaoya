// Package stockquote fetches US stock quotes from multiple
// independent no-key sources, tried in order: Yahoo Finance's
// chart API first (live price, change, day range, volume), then
// Nasdaq's quote API. A stock price is a precise number; it must
// come from a quote feed, never from web-search snippets.
package stockquote

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"xiaoya-ai/internal/netutil"
)

const (
	defaultYahooBase  = "https://query1.finance.yahoo.com"
	defaultNasdaqBase = "https://api.nasdaq.com"
	userAgent         = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36"
)

type Quote struct {
	Symbol    string
	Name      string
	Price     float64
	Change    float64
	ChangePct float64
	HasChange bool
	DayHigh   float64
	DayLow    float64
	Volume    int64
	AsOf      string // quote time as reported by the source
	Source    string
}

type Client struct {
	yahooBase  string
	nasdaqBase string
	http       *http.Client
}

func NewClient(proxyURL string) (*Client, error) {
	httpClient, err := netutil.NewHTTPClient(proxyURL, 8*time.Second, 10*time.Second, 12*time.Second)
	if err != nil {
		return nil, fmt.Errorf("stockquote: %w", err)
	}
	return &Client{
		yahooBase:  defaultYahooBase,
		nasdaqBase: defaultNasdaqBase,
		http:       httpClient,
	}, nil
}

// Fetch tries each quote source in order and returns the first
// complete quote; only when every source fails does it error.
func (c *Client) Fetch(ctx context.Context, symbol string) (Quote, error) {
	sym := strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(symbol), "$")))
	if sym == "" {
		return Quote{}, fmt.Errorf("stockquote: empty symbol")
	}
	q, err := c.fetchYahoo(ctx, sym)
	if err == nil {
		return q, nil
	}
	q2, err2 := c.fetchNasdaq(ctx, sym)
	if err2 == nil {
		return q2, nil
	}
	return Quote{}, fmt.Errorf("stockquote: all sources failed for %s (yahoo: %v; nasdaq: %v)", sym, err, err2)
}

func (c *Client) fetchYahoo(ctx context.Context, sym string) (Quote, error) {
	endpoint := fmt.Sprintf("%s/v8/finance/chart/%s?interval=1d&range=1d", strings.TrimRight(c.yahooBase, "/"), url.PathEscape(sym))
	var raw struct {
		Chart struct {
			Result []struct {
				Meta struct {
					Symbol             string  `json:"symbol"`
					LongName           string  `json:"longName"`
					ShortName          string  `json:"shortName"`
					RegularMarketPrice float64 `json:"regularMarketPrice"`
					ChartPreviousClose float64 `json:"chartPreviousClose"`
					PreviousClose      float64 `json:"previousClose"`
					DayHigh            float64 `json:"regularMarketDayHigh"`
					DayLow             float64 `json:"regularMarketDayLow"`
					Volume             int64   `json:"regularMarketVolume"`
					MarketTime         int64   `json:"regularMarketTime"`
					TimezoneName       string  `json:"exchangeTimezoneName"`
				} `json:"meta"`
			} `json:"result"`
			Error *struct {
				Description string `json:"description"`
			} `json:"error"`
		} `json:"chart"`
	}
	if err := c.getJSON(ctx, endpoint, &raw); err != nil {
		return Quote{}, err
	}
	if raw.Chart.Error != nil {
		return Quote{}, fmt.Errorf("stockquote: yahoo: %s", raw.Chart.Error.Description)
	}
	if len(raw.Chart.Result) == 0 {
		return Quote{}, fmt.Errorf("stockquote: yahoo: no result for %s", sym)
	}
	m := raw.Chart.Result[0].Meta
	if m.RegularMarketPrice <= 0 {
		return Quote{}, fmt.Errorf("stockquote: yahoo: no price for %s", sym)
	}
	name := m.LongName
	if name == "" {
		name = m.ShortName
	}
	q := Quote{
		Symbol:  sym,
		Name:    name,
		Price:   m.RegularMarketPrice,
		DayHigh: m.DayHigh,
		DayLow:  m.DayLow,
		Volume:  m.Volume,
		Source:  "Yahoo Finance",
	}
	prev := m.ChartPreviousClose
	if prev <= 0 {
		prev = m.PreviousClose
	}
	if prev > 0 {
		q.Change = m.RegularMarketPrice - prev
		q.ChangePct = q.Change / prev * 100
		q.HasChange = true
	}
	if m.MarketTime > 0 {
		loc := time.UTC
		if tz, err := time.LoadLocation(m.TimezoneName); err == nil {
			loc = tz
		}
		q.AsOf = time.Unix(m.MarketTime, 0).In(loc).Format("01-02 15:04")
	}
	return q, nil
}

func (c *Client) fetchNasdaq(ctx context.Context, sym string) (Quote, error) {
	endpoint := fmt.Sprintf("%s/api/quote/%s/info?assetclass=stocks", strings.TrimRight(c.nasdaqBase, "/"), url.PathEscape(sym))
	var raw struct {
		Data *struct {
			Symbol      string `json:"symbol"`
			CompanyName string `json:"companyName"`
			Primary     struct {
				LastSalePrice string `json:"lastSalePrice"`
				NetChange     string `json:"netChange"`
				PctChange     string `json:"percentageChange"`
				LastTrade     string `json:"lastTradeTimestamp"`
			} `json:"primaryData"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, endpoint, &raw); err != nil {
		return Quote{}, err
	}
	if raw.Data == nil || raw.Data.Primary.LastSalePrice == "" {
		return Quote{}, fmt.Errorf("stockquote: nasdaq: no data for %s", sym)
	}
	parse := func(s string) float64 {
		s = strings.NewReplacer("$", "", ",", "", "%", "", "+", "").Replace(strings.TrimSpace(s))
		v, _ := strconv.ParseFloat(s, 64)
		return v
	}
	p := raw.Data.Primary
	price := parse(p.LastSalePrice)
	if price <= 0 {
		return Quote{}, fmt.Errorf("stockquote: nasdaq: no price for %s", sym)
	}
	q := Quote{
		Symbol: sym,
		Name:   strings.TrimSpace(strings.TrimSuffix(raw.Data.CompanyName, " Common Stock")),
		Price:  price,
		AsOf:   p.LastTrade,
		Source: "Nasdaq",
	}
	if p.NetChange != "" {
		// ParseFloat keeps the sign; parse() only strips $ , % +.
		q.Change = parse(p.NetChange)
		q.ChangePct = parse(p.PctChange)
		q.HasChange = true
	}
	return q, nil
}

func (c *Client) getJSON(ctx context.Context, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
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
		return fmt.Errorf("stockquote: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body[:min(len(body), 200)])))
	}
	return json.Unmarshal(body, out)
}
