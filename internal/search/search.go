// Package search provides a web search client that queries a configurable
// LAN SearXNG instance (JSON API) when configured, falling back to Bing's
// public RSS feed otherwise. For SearXNG results, it also fetches a compact
// plain-text excerpt from the top HTML result so the AI can read exact dates
// and figures that don't fit in a search snippet.
package search

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/proxy"
	"xiaoya-ai/internal/certs"
)

const defaultSearchBase = "https://www.bing.com"

type Result struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
	Excerpt string `json:"excerpt,omitempty"`
}

type Client struct {
	searxURL string
	base     string
	http     *http.Client
}

func NewClient(searchURL, proxyURL string) *Client {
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
		searxURL: strings.TrimRight(strings.TrimSpace(searchURL), "/"),
		base:     defaultSearchBase,
		http:     &http.Client{Transport: transport, Timeout: 12 * time.Second},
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

var (
	scriptStyleRe = regexp.MustCompile(`(?is)<(script|style|noscript|svg|nav|header|footer)[^>]*>.*?</(script|style|noscript|svg|nav|header|footer)>`)
	htmlTagRe     = regexp.MustCompile(`<[^>]+>`)
)

func (c *Client) Search(ctx context.Context, query, category string, maxResults int) ([]Result, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, fmt.Errorf("search: empty query")
	}
	if maxResults <= 0 {
		maxResults = 6
	}
	cat := strings.ToLower(strings.TrimSpace(category))
	if c.searxURL != "" {
		return c.searchSearXNG(ctx, q, cat, maxResults)
	}
	return c.searchBingRSS(ctx, q, maxResults)
}

func (c *Client) searchSearXNG(ctx context.Context, q, category string, maxResults int) ([]Result, error) {
	endpoint := fmt.Sprintf("%s/search?q=%s&format=json", c.searxURL, url.QueryEscape(q))
	if category == "news" {
		endpoint += "&categories=news"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("search: searxng HTTP %d", resp.StatusCode)
	}

	var payload struct {
		Answers   []any `json:"answers"`
		Infoboxes []struct {
			Infobox string `json:"infobox"`
			Content string `json:"content"`
		} `json:"infoboxes"`
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("search: parse searxng json: %w", err)
	}

	out := make([]Result, 0, maxResults+2)
	for _, a := range payload.Answers {
		switch v := a.(type) {
		case string:
			if t := cleanText(v); t != "" {
				out = append(out, Result{Title: "直接答案", Snippet: t})
			}
		case map[string]any:
			if s, _ := v["answer"].(string); cleanText(s) != "" {
				out = append(out, Result{Title: "直接答案", Snippet: cleanText(s)})
			}
		}
	}
	for _, ib := range payload.Infoboxes {
		if t := cleanText(ib.Content); t != "" {
			out = append(out, Result{Title: cleanText(ib.Infobox), Snippet: t})
		}
	}
	for _, it := range payload.Results {
		title := cleanText(it.Title)
		snippet := cleanText(it.Content)
		u := strings.TrimSpace(it.URL)
		if title == "" && snippet == "" {
			continue
		}
		out = append(out, Result{
			Title:   title,
			URL:     u,
			Snippet: snippet,
		})
		if len(out) >= maxResults {
			break
		}
	}

	// Best-effort: for general web results, fetch a concise plain-text excerpt
	// from the first HTML result so table/calendar pages give exact dates and numbers.
	// News results already carry fresh headlines and summaries.
	if category != "news" {
		for i := range out {
			u := strings.ToLower(out[i].URL)
			if strings.HasPrefix(u, "http") && !strings.HasSuffix(u, ".pdf") {
				if excerpt := c.fetchExcerpt(ctx, out[i].URL, 4000); excerpt != "" {
					out[i].Excerpt = excerpt
				}
				break
			}
		}
	}
	return out, nil
}

func (c *Client) fetchExcerpt(ctx context.Context, pageURL string, maxRunes int) string {
	fCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(fCtx, http.MethodGet, pageURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := c.http.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return ""
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if ct != "" && !strings.Contains(ct, "text/html") && !strings.Contains(ct, "text/plain") {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return ""
	}
	cleaned := scriptStyleRe.ReplaceAllString(string(raw), " ")
	text := cleanText(cleaned)
	runes := []rune(text)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "..."
	}
	return text
}

func (c *Client) searchBingRSS(ctx context.Context, q string, maxResults int) ([]Result, error) {
	mkt := "en-US"
	if hasCJK(q) {
		mkt = "zh-CN"
	}
	endpoint := fmt.Sprintf("%s/search?q=%s&format=rss&mkt=%s&setlang=%s",
		c.base, url.QueryEscape(q), mkt, mkt)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	if mkt == "zh-CN" {
		req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("search: HTTP %d", resp.StatusCode)
	}

	var feed struct {
		Channel struct {
			Items []struct {
				Title       string `xml:"title"`
				Link        string `xml:"link"`
				Description string `xml:"description"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal(body, &feed); err != nil {
		return nil, fmt.Errorf("search: parse rss: %w", err)
	}

	out := make([]Result, 0, maxResults)
	for _, it := range feed.Channel.Items {
		title := cleanText(it.Title)
		snippet := cleanText(it.Description)
		if title == "" && snippet == "" {
			continue
		}
		out = append(out, Result{
			Title:   title,
			URL:     strings.TrimSpace(it.Link),
			Snippet: snippet,
		})
		if len(out) >= maxResults {
			break
		}
	}
	return out, nil
}

func cleanText(s string) string {
	s = htmlTagRe.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}

func hasCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}
