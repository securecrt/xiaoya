package music

import (
	"context"
	"encoding/json"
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
		case "/modes":
			_, _ = w.Write([]byte(`{"modes":[{"text":"专注模式","entry_type":"scene_mode","scene_mode_id":101,"sub_queue_type":"focus"}]}`))
		case "/play_mode":
			_, _ = w.Write([]byte(`{"ok":true,"mode":"专注模式","count":15}`))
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
	if _, err := c.PlayQuery(context.Background(), "周杰伦"); err != nil || lastPath != "POST /play" {
		t.Fatalf("PlayQuery: lastPath=%q err=%v", lastPath, err)
	}
	st, err := c.Status(context.Background())
	if err != nil || st.State != "playing" || st.Track == nil || st.Track.Title != "晴天" {
		t.Fatalf("Status: %+v err=%v", st, err)
	}
	modes, err := c.Modes(context.Background())
	if err != nil || len(modes) != 1 || modes[0].Text != "专注模式" {
		t.Fatalf("Modes: %+v err=%v", modes, err)
	}
	modeName, cnt, _, err := c.PlayMode(context.Background(), "专注")
	if err != nil || modeName != "专注模式" || cnt != 15 {
		t.Fatalf("PlayMode: mode=%q cnt=%d err=%v", modeName, cnt, err)
	}
}

// sodam-svc's TrackItem has no serde defaults, so a Track re-posted to /play
// must serialize every field even when it is empty/false.
func TestTrackJSONKeepsAllFieldsForRoundTrip(t *testing.T) {
	raw, err := json.Marshal(Track{ID: "1", Title: "晴天"})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"id", "title", "artist", "album", "artist_id", "album_id", "cover", "duration_seconds", "vip"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("Track JSON missing required field %q: %s", k, raw)
		}
	}
}
