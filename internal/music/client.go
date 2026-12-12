// Package music integrates xiaoya-ai with sodam-svc (the headless Soda Music
// service on the LAN PVE/NUC host). The service owns login, search, the
// queue and the m4a cache; playback itself is local (see LocalPlayer).
package music

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Track mirrors sodam-svc's TrackItem. Every field is required by the Rust
// side's deserializer, so none may be omitted when a track is round-tripped
// back through POST /play (e.g. clicking a playlist row in the web UI).
type Track struct {
	ID              string `json:"id"`
	Title           string `json:"title"`
	Artist          string `json:"artist"`
	Album           string `json:"album"`
	ArtistID        string `json:"artist_id"`
	AlbumID         string `json:"album_id"`
	Cover           string `json:"cover"`
	DurationSeconds int    `json:"duration_seconds"`
	VIP             bool   `json:"vip"`
}

type Health struct {
	OK       bool `json:"ok"`
	LoggedIn bool `json:"logged_in"`
}

type SceneMode struct {
	Text         string `json:"text"`
	EntryType    string `json:"entry_type"`
	SceneModeID  int64  `json:"scene_mode_id"`
	SubQueueType string `json:"sub_queue_type"`
	Cover        string `json:"cover,omitempty"`
}

type LyricLine struct {
	Time float64 `json:"time"`
	Text string  `json:"text"`
}

type Status struct {
	State           string  `json:"state"`
	Track           *Track  `json:"track"`
	PositionSeconds float64 `json:"position_seconds"`
	DurationSeconds float64 `json:"duration_seconds"`
	Volume          float64 `json:"volume"`
	Quality         string  `json:"quality"`
	Preview         bool    `json:"preview"`
	QueueIndex      int     `json:"queue_index"`
	QueueLen        int     `json:"queue_len"`
	Queue           []Track `json:"queue,omitempty"`
	ModeName        string  `json:"mode_name,omitempty"`
	QueueGen        uint64  `json:"queue_gen,omitempty"`
	Error           string  `json:"error,omitempty"`
}

type Client struct {
	mu      sync.RWMutex
	baseURL string
	http    *http.Client
}

func NewClient(baseURL string) *Client {
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
		ResponseHeaderTimeout: 10 * time.Second,
	}
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		http:    &http.Client{Transport: transport, Timeout: 12 * time.Second},
	}
}

func (c *Client) SetURL(u string) {
	c.mu.Lock()
	c.baseURL = strings.TrimRight(strings.TrimSpace(u), "/")
	c.mu.Unlock()
}

func (c *Client) URL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.baseURL
}

func (c *Client) Configured() bool {
	return c.URL() != ""
}

func (c *Client) Health(ctx context.Context) (Health, error) {
	var out Health
	err := c.doJSON(ctx, http.MethodGet, "/health", nil, &out)
	return out, err
}

func (c *Client) LoginQR(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(ctx, http.MethodPost, "/login/qr", nil, &out)
	return out, err
}

func (c *Client) LoginStatus(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(ctx, http.MethodGet, "/login/status", nil, &out)
	return out, err
}

func (c *Client) Search(ctx context.Context, query string) ([]Track, error) {
	var out struct {
		Tracks []Track `json:"tracks"`
	}
	path := "/search?q=" + url.QueryEscape(strings.TrimSpace(query))
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Tracks, nil
}

// HTTPError is a non-2xx response from sodam-svc. Callers that
// branch on the failure kind (404 = no such mode) use errors.As
// on the status code instead of matching message text.
type HTTPError struct {
	StatusCode int
	Message    string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("music: HTTP %d: %s", e.StatusCode, e.Message)
}

// Play responses carry the queue generation the service claimed
// for the new queue; callers track it so playback teardown can be
// decided by generation handshake, not by timing.
type playResponse struct {
	OK       bool   `json:"ok"`
	QueueGen uint64 `json:"queue_gen"`
}

func (c *Client) PlayQuery(ctx context.Context, query string) (uint64, error) {
	var out playResponse
	err := c.doJSON(ctx, http.MethodPost, "/play", map[string]any{"query": strings.TrimSpace(query)}, &out)
	return out.QueueGen, err
}

func (c *Client) PlayTracks(ctx context.Context, tracks []Track, index int) (uint64, error) {
	var out playResponse
	err := c.doJSON(ctx, http.MethodPost, "/play", map[string]any{"tracks": tracks, "index": index}, &out)
	return out.QueueGen, err
}

// AdvanceRequest moves the service queue. Finished=true is the
// natural-end handshake: the service advances only when QueueGen
// and TrackID still match its current track, so a stale finish
// from a replaced session cannot skip a song. Manual next/prev
// leave Finished false and always move. PositionSeconds is the
// speaker-local playback position, reported for radio refill
// bookkeeping (played-media history).
type AdvanceRequest struct {
	QueueGen        uint64  `json:"queue_gen"`
	TrackID         string  `json:"track_id"`
	PositionSeconds float64 `json:"position_seconds"`
	Finished        bool    `json:"finished"`
}

type AdvanceResult struct {
	OK         bool   `json:"ok"`
	Advanced   bool   `json:"advanced"`
	QueueGen   uint64 `json:"queue_gen"`
	State      string `json:"state"`
	Track      *Track `json:"track"`
	QueueIndex int    `json:"queue_index"`
}

func (c *Client) Next(ctx context.Context, req AdvanceRequest) (AdvanceResult, error) {
	var out AdvanceResult
	err := c.doJSON(ctx, http.MethodPost, "/next", req, &out)
	return out, err
}

func (c *Client) Prev(ctx context.Context, req AdvanceRequest) (AdvanceResult, error) {
	var out AdvanceResult
	err := c.doJSON(ctx, http.MethodPost, "/prev", req, &out)
	return out, err
}

func (c *Client) PlayIndex(ctx context.Context, index int, positionSeconds float64) (AdvanceResult, error) {
	var out AdvanceResult
	err := c.doJSON(ctx, http.MethodPost, "/play_index", map[string]any{
		"index":            index,
		"position_seconds": positionSeconds,
	}, &out)
	return out, err
}

func (c *Client) Stop(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPost, "/stop", nil, nil)
}

func (c *Client) Status(ctx context.Context) (Status, error) {
	var out Status
	err := c.doJSON(ctx, http.MethodGet, "/status", nil, &out)
	return out, err
}

func (c *Client) Modes(ctx context.Context) ([]SceneMode, error) {
	var out struct {
		Modes []SceneMode `json:"modes"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/modes", nil, &out); err != nil {
		return nil, err
	}
	return out.Modes, nil
}

func (c *Client) PlayMode(ctx context.Context, mode string) (string, int, uint64, error) {
	var out struct {
		OK       bool   `json:"ok"`
		Mode     string `json:"mode"`
		Count    int    `json:"count"`
		QueueGen uint64 `json:"queue_gen"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/play_mode", map[string]any{"mode": strings.TrimSpace(mode)}, &out); err != nil {
		return "", 0, 0, err
	}
	return out.Mode, out.Count, out.QueueGen, nil
}

func (c *Client) Lyrics(ctx context.Context, trackID string) ([]LyricLine, error) {
	path := "/lyrics"
	if id := strings.TrimSpace(trackID); id != "" {
		path += "?id=" + url.QueryEscape(id)
	}
	var out struct {
		Lines []LyricLine `json:"lines"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Lines, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody any, out any) error {
	base := c.URL()
	if base == "" {
		return fmt.Errorf("music: sodam-svc url is not configured")
	}
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var errObj struct {
			Error string `json:"error"`
		}
		msg := strings.TrimSpace(string(data))
		if json.Unmarshal(data, &errObj) == nil && errObj.Error != "" {
			msg = errObj.Error
		}
		return &HTTPError{StatusCode: resp.StatusCode, Message: msg}
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}
