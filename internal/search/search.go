// Package search queries a configurable LAN SearXNG instance (JSON API) for
// live web and news results. For general web results, it also fetches a
// compact plain-text excerpt from the top HTML result so the AI can read
// details that do not fit in a search snippet.
package search

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/proxy"
	"xiaoya-ai/internal/certs"
)

type Result struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
	Excerpt string `json:"excerpt,omitempty"`
}

type Client struct {
	searxURL string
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
	if c.searxURL == "" {
		return nil, fmt.Errorf("search: searxng url is not configured")
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, fmt.Errorf("search: empty query")
	}
	if maxResults <= 0 {
		maxResults = 6
	}
	cat := strings.ToLower(strings.TrimSpace(category))

	endpoint := fmt.Sprintf("%s/search?q=%s&format=json", c.searxURL, url.QueryEscape(q))
	if cat == "news" {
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
	// from the first HTML result so table/detail pages give exact dates and numbers.
	// News results already carry fresh headlines and summaries.
	if cat != "news" {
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

func cleanText(s string) string {
	s = htmlTagRe.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}
