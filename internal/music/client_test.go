package music

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientEndpoints(t *testing.T) {
	var lastPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.Method + " " + r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"ok":true,"logged_in":true}`))
		case "/search":
			_, _ = w.Write([]byte(`{"tracks":[{"id":"1","title":"晴天","artist":"周杰伦","duration_seconds":269}]}`))
		case "/status":
			_, _ = w.Write([]byte(`{"state":"playing","track":{"id":"1","title":"晴天","artist":"周杰伦"},"queue_len":1}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL)
	h, err := c.Health(context.Background())
	if err != nil || !h.OK || !h.LoggedIn {
		t.Fatalf("Health: %+v err=%v", h, err)
	}
	tracks, err := c.Search(context.Background(), "周杰伦")
	if err != nil || len(tracks) != 1 || tracks[0].Title != "晴天" {
		t.Fatalf("Search: %+v err=%v", tracks, err)
	}
	if err := c.PlayQuery(context.Background(), "周杰伦"); err != nil || lastPath != "POST /play" {
		t.Fatalf("PlayQuery: lastPath=%q err=%v", lastPath, err)
	}
	st, err := c.Status(context.Background())
	if err != nil || st.State != "playing" || st.Track == nil || st.Track.Title != "晴天" {
		t.Fatalf("Status: %+v err=%v", st, err)
	}
}
