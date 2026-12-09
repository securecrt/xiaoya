// Package search queries a configurable LAN SearXNG instance (JSON API) for
// live web and news results. For general web results, it also fetches a
// compact plain-text excerpt from the top HTML result so the AI can read
// details that do not fit in a search snippet.
package search

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"xiaoya-ai/internal/netutil"
)

type Result struct {
	Title     string `json:"title"`
	URL       string `json:"url"`
	Snippet   string `json:"snippet"`
	Excerpt   string `json:"excerpt,omitempty"`
	Published string `json:"published,omitempty"` // YYYY-MM-DD when the engine reports it
}

type Client struct {
	searxURL string
	http     *http.Client
}

func NewClient(searchURL, proxyURL string) (*Client, error) {
	httpClient, err := netutil.NewHTTPClient(proxyURL, 8*time.Second, 10*time.Second, 12*time.Second)
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}
	return &Client{
		searxURL: strings.TrimRight(strings.TrimSpace(searchURL), "/"),
		http:     httpClient,
	}, nil
}

var (
	scriptStyleRe = regexp.MustCompile(`(?is)<(script|style|noscript|svg|nav|header|footer)[^>]*>.*?</(script|style|noscript|svg|nav|header|footer)>`)
	htmlTagRe     = regexp.MustCompile(`<[^>]+>`)
)

// Search runs a SearXNG query. timeRange, when one of
// day/week/month/year, is passed through as SearXNG's recency
// filter — the way to ask for "today's" results; a literal date
// string inside the query only pollutes matching.
func (c *Client) Search(ctx context.Context, query, category string, maxResults int, timeRange string) ([]Result, error) {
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
	switch strings.ToLower(strings.TrimSpace(timeRange)) {
	case "day", "week", "month", "year":
		endpoint += "&time_range=" + strings.ToLower(strings.TrimSpace(timeRange))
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
			Title         string `json:"title"`
			URL           string `json:"url"`
			Content       string `json:"content"`
			PublishedDate string `json:"publishedDate"`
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
			Title:     title,
			URL:       u,
			Snippet:   snippet,
			Published: normalizeDate(it.PublishedDate),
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

// normalizeDate reduces a SearXNG publishedDate (ISO 8601 in
// varying shapes) to YYYY-MM-DD; unparseable values yield "".
func normalizeDate(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		if _, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return s[:10]
		}
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format("2006-01-02")
		}
	}
	return ""
}

func cleanText(s string) string {
	s = htmlTagRe.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}
