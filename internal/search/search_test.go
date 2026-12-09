package search

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSearchSearXNGAndExcerpt(t *testing.T) {
	var gotCat string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/search" {
			gotCat = r.URL.Query().Get("categories")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[{"title":"UCSC Calendar","url":"` + srv.URL + `/cal","content":"Academic dates"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><script>bad()</script><body><p>Winter Break starts Dec 12, 2026.</p></body></html>`))
	}))
	defer srv.Close()

	c := &Client{searxURL: srv.URL, base: srv.URL, http: srv.Client()}
	res, err := c.Search(context.Background(), "UCSC 2026 winter break", "general", 5)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(res) != 1 || res[0].Title != "UCSC Calendar" || res[0].Excerpt != "Winter Break starts Dec 12, 2026." {
		t.Fatalf("unexpected results: %+v", res)
	}

	resNews, err := c.Search(context.Background(), "Intel INTC stock", "news", 5)
	if err != nil {
		t.Fatalf("Search news: %v", err)
	}
	if gotCat != "news" || len(resNews) != 1 || resNews[0].Excerpt != "" {
		t.Fatalf("unexpected news results: cat=%q res=%+v", gotCat, resNews)
	}
}

func TestSearchParsesRSSFallback(t *testing.T) {
	var gotMkt string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMkt = r.URL.Query().Get("mkt")
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8" ?>
<rss version="2.0"><channel>
  <item>
    <title>UCSC Academic Calendar &amp; 2026</title>
    <link>https://registrar.ucsc.edu/</link>
    <description>&lt;b&gt;Winter Break&lt;/b&gt; starts Dec 12, 2026.</description>
  </item>
</channel></rss>`))
	}))
	defer srv.Close()

	c := &Client{base: srv.URL, http: srv.Client()}
	res, err := c.Search(context.Background(), "加州大学寒假", "", 5)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if gotMkt != "zh-CN" {
		t.Fatalf("expected zh-CN mkt for CJK query, got %q", gotMkt)
	}
	if len(res) != 1 || res[0].Snippet != "Winter Break starts Dec 12, 2026." {
		t.Fatalf("unexpected results: %+v", res)
	}
}
