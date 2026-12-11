// Package catalog maintains the dynamic model/voice catalog behind
// the Web admin UI's Gemini dropdowns.
//
// Nothing is hardcoded in the UI: on demand, the speaker fetches the
// model list (ListModels) and the prebuilt voice list (ListVoices)
// from the Gemini API with the configured API key and caches both in
// a JSON file (models_cache.json) beside the speaker config. The
// model list is classified into Live models (bidiGenerateContent)
// for the conversation dropdown and text models (generateContent
// without bidiGenerateContent) for the backend-decider dropdowns.
// Before the first successful fetch, the catalog falls back to
// built-in seed lists (the options the UI used to hardcode) so the
// form always works.
//
// The two fetches degrade independently: if the voice fetch fails
// while the model fetch succeeds, the refresh still lands, keeping
// the previously cached voices and flagging the result as partial
// (VoicesStale + Warning) instead of failing outright.
package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"xiaoya-ai/internal/config"
	"xiaoya-ai/internal/netutil"
)

// CacheFileName is the catalog cache file, stored beside config.json.
const CacheFileName = "models_cache.json"

// Model is one selectable model in the catalog (Live or text).
type Model struct {
	Name             string `json:"name"` // without the "models/" prefix
	DisplayName      string `json:"display_name,omitempty"`
	InputTokenLimit  int    `json:"input_token_limit,omitempty"`
	OutputTokenLimit int    `json:"output_token_limit,omitempty"`
}

// Voice is one selectable prebuilt voice. ID is the speaker name the
// Live API expects in the session config (e.g. "Puck", "Leda"); the
// remaining fields are descriptive metadata from the Voices API.
type Voice struct {
	ID           string `json:"id"`
	DisplayName  string `json:"display_name,omitempty"`
	Description  string `json:"description,omitempty"`
	Gender       string `json:"gender,omitempty"`
	Pitch        string `json:"pitch,omitempty"`
	Persona      string `json:"persona,omitempty"`
	Context      string `json:"context,omitempty"`
	Accent       string `json:"accent,omitempty"`
	LanguageCode string `json:"language_code,omitempty"`
	RegionCode   string `json:"region_code,omitempty"`
}

// Catalog is the full dropdown data set served to the Web UI.
type Catalog struct {
	// FetchedAt is when the lists were last fetched from the API
	// (RFC 3339); empty when serving built-in defaults.
	FetchedAt  string  `json:"fetched_at,omitempty"`
	Fetched    bool    `json:"fetched"` // false = built-in defaults, not yet fetched
	LiveModels []Model `json:"live_models"`
	// TextModels are the standard-API models (generateContent, no
	// bidiGenerateContent) offered for the backend decision model
	// and its fallback chain.
	TextModels []Model `json:"text_models"`
	Voices     []Voice `json:"voices"`
	// VoicesStale marks a refresh where the model fetch succeeded
	// but the voice fetch failed and previous voices were kept.
	VoicesStale bool `json:"voices_stale,omitempty"`
	// Warning carries a human-readable note about a partial refresh.
	Warning string `json:"warning,omitempty"`
}

// Defaults returns the built-in seed catalog used before the first
// successful API fetch: the Live-model options, the text-model
// options (the ones the decider field's datalist used to offer) and
// the voice names the Web UI previously hardcoded.
func Defaults() Catalog {
	live := []string{
		"gemini-3.8-live",
		"gemini-3.8-live-extended-thinking",
		"gemini-2.5-flash-native-audio-latest",
		"gemini-4-live",
	}
	models := make([]Model, 0, len(live))
	for _, n := range live {
		models = append(models, Model{Name: n})
	}
	text := []string{
		"gemini-3-flash-preview",
		"gemini-3.6-flash",
		"gemini-flash-latest",
		"gemini-flash-lite-latest",
	}
	textModels := make([]Model, 0, len(text))
	for _, n := range text {
		textModels = append(textModels, Model{Name: n})
	}
	voices := make([]Voice, 0, len(config.AvailableVoices()))
	for _, v := range config.AvailableVoices() {
		voices = append(voices, Voice{ID: v})
	}
	return Catalog{LiveModels: models, TextModels: textModels, Voices: voices}
}

// --- ListModels parsing / classification ---

type listModelsResponse struct {
	Models []struct {
		Name                       string   `json:"name"`
		DisplayName                string   `json:"displayName"`
		InputTokenLimit            int      `json:"inputTokenLimit"`
		OutputTokenLimit           int      `json:"outputTokenLimit"`
		SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
		SupportedActions           []string `json:"supportedActions"`
	} `json:"models"`
	NextPageToken      string    `json:"nextPageToken,omitempty"`
	NextPageTokenSnake string    `json:"next_page_token,omitempty"`
	Error              *apiError `json:"error,omitempty"`
}

type apiError struct {
	Message string `json:"message"`
	Status  string `json:"status"`
}

// pageToken picks the effective next-page token from a list
// response. The token field has appeared under both the camelCase
// (nextPageToken) and snake_case (next_page_token) spellings across
// Google APIs — the Voices API uses snake_case, ListModels
// camelCase — so both are read, snake_case first.
func pageToken(camel, snake string) string {
	if snake != "" {
		return snake
	}
	return camel
}

// ParseListModels extracts the selectable models from one
// ListModels response page, classified by capability: a model is a
// Live model when it supports bidiGenerateContent, and a text model
// when it supports generateContent but not bidiGenerateContent
// (embeddings, image-only, TTS-only and similar single-purpose
// models support neither and stay out of both lists). The wire
// format has carried the method list under two field names across
// API revisions (supportedGenerationMethods, supportedActions); both
// are honored. Both lists are sorted by name. The third return
// value is the next-page token ("" when this is the last page).
func ParseListModels(data []byte) (live, text []Model, nextPageToken string, err error) {
	var resp listModelsResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, nil, "", fmt.Errorf("catalog: parse ListModels response: %w", err)
	}
	if resp.Error != nil {
		return nil, nil, "", fmt.Errorf("catalog: ListModels error %s: %s", resp.Error.Status, resp.Error.Message)
	}
	live = []Model{}
	text = []Model{}
	for _, m := range resp.Models {
		name := strings.TrimPrefix(m.Name, "models/")
		if name == "" {
			continue
		}
		methods := make(map[string]bool, len(m.SupportedGenerationMethods)+len(m.SupportedActions))
		for _, s := range m.SupportedGenerationMethods {
			methods[s] = true
		}
		for _, s := range m.SupportedActions {
			methods[s] = true
		}
		entry := Model{
			Name:             name,
			DisplayName:      m.DisplayName,
			InputTokenLimit:  m.InputTokenLimit,
			OutputTokenLimit: m.OutputTokenLimit,
		}
		switch {
		case methods["bidiGenerateContent"]:
			live = append(live, entry)
		case methods["generateContent"]:
			text = append(text, entry)
		}
	}
	sort.Slice(live, func(i, j int) bool { return live[i].Name < live[j].Name })
	sort.Slice(text, func(i, j int) bool { return text[i].Name < text[j].Name })
	return live, text, pageToken(resp.NextPageToken, resp.NextPageTokenSnake), nil
}

// --- ListVoices parsing ---

// The Voices API speaks snake_case (display_name, language_code, ...),
// unlike ListModels' camelCase.
type listVoicesResponse struct {
	Voices []struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		DisplayName  string `json:"display_name"`
		Description  string `json:"description"`
		Gender       string `json:"gender"`
		Pitch        string `json:"pitch"`
		Persona      string `json:"persona"`
		Context      string `json:"context"`
		Accent       string `json:"accent"`
		LanguageCode string `json:"language_code"`
		RegionCode   string `json:"region_code"`
	} `json:"voices"`
	NextPageToken      string    `json:"nextPageToken,omitempty"`
	NextPageTokenSnake string    `json:"next_page_token,omitempty"`
	Error              *apiError `json:"error,omitempty"`
}

// ParseVoices extracts the voice list from one ListVoices response
// page. A voice's ID is its speaker name: taken from the id field
// when present, otherwise derived from the resource name's last path
// segment. The result is sorted by ID.
func ParseVoices(data []byte) (voices []Voice, nextPageToken string, err error) {
	var resp listVoicesResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, "", fmt.Errorf("catalog: parse ListVoices response: %w", err)
	}
	if resp.Error != nil {
		return nil, "", fmt.Errorf("catalog: ListVoices error %s: %s", resp.Error.Status, resp.Error.Message)
	}
	voices = []Voice{}
	for _, v := range resp.Voices {
		id := v.ID
		if id == "" && v.Name != "" {
			id = v.Name[strings.LastIndex(v.Name, "/")+1:]
		}
		if id == "" {
			continue
		}
		voices = append(voices, Voice{
			ID:           id,
			DisplayName:  v.DisplayName,
			Description:  v.Description,
			Gender:       v.Gender,
			Pitch:        v.Pitch,
			Persona:      v.Persona,
			Context:      v.Context,
			Accent:       v.Accent,
			LanguageCode: v.LanguageCode,
			RegionCode:   v.RegionCode,
		})
	}
	sort.Slice(voices, func(i, j int) bool { return voices[i].ID < voices[j].ID })
	return voices, pageToken(resp.NextPageToken, resp.NextPageTokenSnake), nil
}

// --- Fetch ---

// httpBaseURL derives the standard-API base (scheme://host) from the
// configured Gemini base URL, mirroring the decider client: the config
// stores the Live WebSocket URL (wss://...), the REST API lives on the
// same host over HTTPS.
func httpBaseURL(baseURL string) (string, error) {
	base := strings.TrimSpace(baseURL)
	if base == "" {
		base = "https://generativelanguage.googleapis.com"
	}
	switch {
	case strings.HasPrefix(base, "wss://"):
		base = "https://" + strings.TrimPrefix(base, "wss://")
	case strings.HasPrefix(base, "ws://"):
		base = "http://" + strings.TrimPrefix(base, "ws://")
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("catalog: invalid api base url %q", baseURL)
	}
	return u.Scheme + "://" + u.Host, nil
}

func newAPIClient(proxyURL string) (*http.Client, error) {
	httpClient, err := netutil.NewHTTPClient(proxyURL, 10*time.Second, 20*time.Second, 30*time.Second)
	if err != nil {
		return nil, fmt.Errorf("catalog: %w", err)
	}
	return httpClient, nil
}

func getJSON(ctx context.Context, client *http.Client, endpoint, apiKey string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-goog-api-key", apiKey)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		var env struct {
			Error *apiError `json:"error,omitempty"`
		}
		msg := ""
		if json.Unmarshal(raw, &env) == nil && env.Error != nil {
			msg = env.Error.Message
		}
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
	}
	return raw, nil
}

// FetchModels retrieves the model lists from ListModels, classified
// into Live and text models (see ParseListModels), following
// pagination tokens until the last page.
func FetchModels(ctx context.Context, client *http.Client, base, apiKey string) (live, text []Model, err error) {
	const maxPages = 20
	live = []Model{}
	text = []Model{}
	token := ""
	for page := 0; page < maxPages; page++ {
		endpoint := base + "/v1beta/models?pageSize=1000"
		if token != "" {
			endpoint += "&pageToken=" + url.QueryEscape(token)
		}
		raw, err := getJSON(ctx, client, endpoint, apiKey)
		if err != nil {
			return nil, nil, fmt.Errorf("catalog: ListModels %w", err)
		}
		pageLive, pageText, next, err := ParseListModels(raw)
		if err != nil {
			return nil, nil, err
		}
		live = append(live, pageLive...)
		text = append(text, pageText...)
		token = next
		if token == "" {
			break
		}
	}
	if token != "" {
		return nil, nil, fmt.Errorf("catalog: ListModels pagination exceeded %d pages; refusing truncated catalog", maxPages)
	}
	if len(live) == 0 {
		return nil, nil, fmt.Errorf("catalog: ListModels returned no Live-capable models")
	}
	sort.Slice(live, func(i, j int) bool { return live[i].Name < live[j].Name })
	sort.Slice(text, func(i, j int) bool { return text[i].Name < text[j].Name })
	return live, text, nil
}

// keepVoice is the ingest filter for the voice catalog. The full
// preset catalog runs to thousands of voices across dozens of
// languages, but this speaker only ever uses two slices of it: the
// classic named catalog (single-word ids with no hyphen — achernar,
// leda, puck, ...) and the Chinese voices (language_code zh-*),
// which sit on the last pages of the listing. Everything else is
// discarded at ingest and never enters the cache.
func keepVoice(v Voice) bool {
	if !strings.Contains(v.ID, "-") {
		return true
	}
	return strings.HasPrefix(v.LanguageCode, "zh")
}

// FetchVoices retrieves the prebuilt voice list from ListVoices,
// following pagination tokens through every page (the Chinese
// voices sit at the very end of the listing), and keeps only the
// voices keepVoice admits.
func FetchVoices(ctx context.Context, client *http.Client, base, apiKey string) ([]Voice, error) {
	const maxPages = 20
	all := []Voice{}
	token := ""
	for page := 0; page < maxPages; page++ {
		endpoint := base + "/v1beta/voices?type=prebuilt&pageSize=1000"
		if token != "" {
			endpoint += "&pageToken=" + url.QueryEscape(token)
		}
		raw, err := getJSON(ctx, client, endpoint, apiKey)
		if err != nil {
			return nil, fmt.Errorf("catalog: ListVoices %w", err)
		}
		voices, next, err := ParseVoices(raw)
		if err != nil {
			return nil, err
		}
		for _, v := range voices {
			if keepVoice(v) {
				all = append(all, v)
			}
		}
		token = next
		if token == "" {
			break
		}
	}
	if token != "" {
		return nil, fmt.Errorf("catalog: ListVoices pagination exceeded %d pages; refusing truncated catalog", maxPages)
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("catalog: ListVoices returned no voices")
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	return all, nil
}

// mergeVoices decides which voice list a refresh lands with: the
// freshly fetched list on success, otherwise the previous list,
// flagged stale so the UI can report the partial success.
func mergeVoices(fetched []Voice, fetchErr error, previous []Voice) (voices []Voice, stale bool) {
	if fetchErr == nil && len(fetched) > 0 {
		return fetched, false
	}
	return previous, true
}

// --- Store ---

// Store persists the catalog cache beside the config file and serves
// the cached (or default) catalog to the Web UI.
type Store struct {
	// refreshMu serializes whole Refresh calls so concurrent
	// refreshes cannot interleave fetch/save and land out of order.
	refreshMu sync.Mutex
	mu        sync.Mutex
	path      string
	loaded    bool
	cur       Catalog
}

// cloneCatalog deep-copies the catalog slices so callers cannot
// mutate the store's cached lists through a returned value.
func cloneCatalog(c Catalog) Catalog {
	clone := func(models []Model) []Model {
		if models == nil {
			return nil
		}
		return append([]Model{}, models...)
	}
	c.LiveModels = clone(c.LiveModels)
	c.TextModels = clone(c.TextModels)
	if c.Voices != nil {
		c.Voices = append([]Voice{}, c.Voices...)
	}
	return c
}

// NewStore creates a Store whose cache file lives in dir (the config
// file's directory).
func NewStore(dir string) *Store {
	return &Store{path: filepath.Join(dir, CacheFileName)}
}

// Path returns the cache file path.
func (s *Store) Path() string { return s.path }

// Get returns the cached catalog, or the built-in defaults when no
// cache file exists yet (or it cannot be parsed).
func (s *Store) Get() Catalog {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		s.cur = Defaults()
		if data, err := os.ReadFile(s.path); err == nil {
			var cached Catalog
			if json.Unmarshal(data, &cached) == nil && len(cached.LiveModels) > 0 {
				if len(cached.Voices) == 0 {
					cached.Voices = Defaults().Voices
				}
				// Caches written before text models were tracked
				// have none; serve the seed list until the next
				// refresh lands the fetched one.
				if len(cached.TextModels) == 0 {
					cached.TextModels = Defaults().TextModels
				}
				s.cur = cached
			}
		}
		s.loaded = true
	}
	return cloneCatalog(s.cur)
}

// Refresh fetches fresh model and voice lists from the API and
// rewrites the cache. The model fetch is authoritative — its failure
// fails the refresh. A voice-fetch failure degrades to keeping the
// previous voices and reporting a partial success.
func (s *Store) Refresh(ctx context.Context, apiKey, baseURL, proxyURL string) (Catalog, error) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	if strings.TrimSpace(apiKey) == "" {
		return Catalog{}, fmt.Errorf("catalog: api key is not configured")
	}
	base, err := httpBaseURL(baseURL)
	if err != nil {
		return Catalog{}, err
	}
	client, err := newAPIClient(proxyURL)
	if err != nil {
		return Catalog{}, err
	}
	models, textModels, err := FetchModels(ctx, client, base, apiKey)
	if err != nil {
		return Catalog{}, err
	}
	fetchedVoices, voicesErr := FetchVoices(ctx, client, base, apiKey)
	voices, stale := mergeVoices(fetchedVoices, voicesErr, s.Get().Voices)
	fresh := Catalog{
		FetchedAt:   time.Now().Format(time.RFC3339),
		Fetched:     true,
		LiveModels:  models,
		TextModels:  textModels,
		Voices:      voices,
		VoicesStale: stale,
	}
	if stale {
		fresh.Warning = "音色列表更新失败，已保留上次的音色名单"
		if voicesErr != nil {
			fresh.Warning += "（" + voicesErr.Error() + "）"
		}
	}
	if err := s.save(fresh); err != nil {
		return Catalog{}, err
	}
	s.mu.Lock()
	s.cur = cloneCatalog(fresh)
	s.loaded = true
	s.mu.Unlock()
	return cloneCatalog(fresh), nil
}

func (s *Store) save(c Catalog) error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// LookupVoiceDisplayName resolves a voice ID to its human display
// name (e.g. "zh-cn-techagent-1" -> "Tech Advisor 1") from the
// catalog cache in dir, falling back to the built-in defaults. The
// cache file is read fresh on every call: this serves rare
// user-facing notices, not a hot path, and a long-lived Store could
// hold a stale copy. Matching is case-insensitive (config stores
// classic voices capitalized, the API lists them lowercase). When no
// display name is known, the ID itself is returned.
func LookupVoiceDisplayName(dir, id string) string {
	cat := Defaults()
	if data, err := os.ReadFile(filepath.Join(dir, CacheFileName)); err == nil {
		var cached Catalog
		if json.Unmarshal(data, &cached) == nil && len(cached.Voices) > 0 {
			cat = cached
		}
	}
	for _, v := range cat.Voices {
		if strings.EqualFold(v.ID, id) && v.DisplayName != "" {
			return v.DisplayName
		}
	}
	return id
}
