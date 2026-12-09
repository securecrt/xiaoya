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
			_, _ = w.Write([]byte(`{"results":[{"title":"Calendar","url":"` + srv.URL + `/cal","content":"Academic dates"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><script>bad()</script><body><p>Break starts Dec 12, 2026.</p></body></html>`))
	}))
	defer srv.Close()

	c := &Client{searxURL: srv.URL, http: srv.Client()}
	res, err := c.Search(context.Background(), "academic calendar", "general", 5, "")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(res) != 1 || res[0].Title != "Calendar" || res[0].Excerpt != "Break starts Dec 12, 2026." {
		t.Fatalf("unexpected results: %+v", res)
	}

	resNews, err := c.Search(context.Background(), "tech news", "news", 5, "")
	if err != nil {
		t.Fatalf("Search news: %v", err)
	}
	if gotCat != "news" || len(resNews) != 1 || resNews[0].Excerpt != "" {
		t.Fatalf("unexpected news results: cat=%q res=%+v", gotCat, resNews)
	}
}

func TestSearchCarriesPublishedDate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[
			{"title":"Today item","url":"https://example.com/a","content":"fresh","publishedDate":"2026-12-09T07:30:00"},
			{"title":"Odd format","url":"https://example.com/b","content":"older","publishedDate":"2026-12-05 10:00:00+00:00"},
			{"title":"Undated","url":"https://example.com/c","content":"no date"}
		]}`))
	}))
	defer srv.Close()

	c := &Client{searxURL: srv.URL, http: srv.Client()}
	res, err := c.Search(context.Background(), "folsom news", "news", 5, "")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(res) != 3 || res[0].Published != "2026-12-09" || res[1].Published != "2026-12-05" || res[2].Published != "" {
		t.Fatalf("unexpected published dates: %+v", res)
	}
}

func TestSearchPassesTimeRange(t *testing.T) {
	var gotTR string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTR = r.URL.Query().Get("time_range")
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer srv.Close()
	c := &Client{searxURL: srv.URL, http: srv.Client()}
	if _, err := c.Search(context.Background(), "folsom news", "news", 5, "day"); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if gotTR != "day" {
		t.Fatalf("time_range = %q, want day", gotTR)
	}
	if _, err := c.Search(context.Background(), "folsom news", "news", 5, "bogus"); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if gotTR != "" {
		t.Fatalf("invalid time_range must be dropped, got %q", gotTR)
	}
}

func TestSearchUnconfiguredReturnsError(t *testing.T) {
	c, err := NewClient("", "")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := c.Search(context.Background(), "hello", "general", 5, ""); err == nil {
		t.Fatal("expected error when searxURL is empty")
	}
}
