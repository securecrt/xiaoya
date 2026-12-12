// Package music integrates xiaoya-ai with sodam-svc (the headless Soda Music
// HTTP/PCM service running on the LAN PVE/NUC host).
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
	PlaybackSeq     uint64  `json:"playback_seq,omitempty"`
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

func (c *Client) Pause(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPost, "/pause", nil, nil)
}
func (c *Client) Resume(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPost, "/resume", nil, nil)
}
func (c *Client) Toggle(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPost, "/toggle", nil, nil)
}
func (c *Client) Stop(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPost, "/stop", nil, nil)
}
func (c *Client) Next(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPost, "/next", nil, nil)
}
func (c *Client) Prev(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPost, "/prev", nil, nil)
}
func (c *Client) PlayIndex(ctx context.Context, index int) error {
	return c.doJSON(ctx, http.MethodPost, "/play_index", map[string]any{"index": index}, nil)
}

func (c *Client) Seek(ctx context.Context, positionSeconds float64) error {
	return c.doJSON(ctx, http.MethodPost, "/seek", map[string]any{"position_seconds": positionSeconds}, nil)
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

// DownloadTrackMP3 fetches one whole track as MP3 bytes. The
// speaker holds it in memory and plays locally: a 3-4 MB file
// crosses the LAN in about a second, after which Wi-Fi stalls
// cannot stutter playback the way the real-time PCM stream did.
func (c *Client) DownloadTrackMP3(ctx context.Context, trackID string) ([]byte, error) {
	base := c.URL()
	if base == "" {
		return nil, fmt.Errorf("music: sodam-svc url is not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		base+"/track.mp3?id="+url.QueryEscape(trackID), nil)
	if err != nil {
		return nil, err
	}
	// Whole-file transfer over a stall-prone Wi-Fi link: no short
	// client timeout (the caller bounds ctx), just dial/header.
	transport := c.http.Transport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 0 // source download + transcode can take >10s
	client := &http.Client{Transport: transport}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, &HTTPError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(string(snippet))}
	}
	const maxTrackBytes = 32 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTrackBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxTrackBytes {
		return nil, fmt.Errorf("music: track %s exceeds %d bytes", trackID, maxTrackBytes)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("music: track %s is empty", trackID)
	}
	return data, nil
}

// ReportFinished tells sodam-svc the speaker's in-memory player
// reached the end of a track; the service advances the queue.
// Generation + track id form the handshake against stale reports.
func (c *Client) ReportFinished(ctx context.Context, queueGen uint64, trackID string) error {
	return c.doJSON(ctx, http.MethodPost, "/playback/finished",
		map[string]any{"queue_gen": queueGen, "track_id": trackID}, nil)
}

// ReportPosition keeps the service status (web progress bar,
// lyrics) in step with the speaker's playback clock.
func (c *Client) ReportPosition(ctx context.Context, queueGen uint64, trackID string, positionSeconds float64) error {
	return c.doJSON(ctx, http.MethodPost, "/playback/position",
		map[string]any{"queue_gen": queueGen, "track_id": trackID, "position_seconds": positionSeconds}, nil)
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
