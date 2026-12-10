package catalog

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"xiaoya-ai/internal/config"
)

// Fixture shaped like a real ListModels response, deliberately
// unsorted and mixing Live-capable and text-only models, plus both
// method-list field styles (supportedGenerationMethods vs
// supportedActions).
const listModelsFixture = `{
  "models": [
    {"name": "models/gemini-3.8-flash", "displayName": "Gemini 3.8 Flash",
     "inputTokenLimit": 1048576, "outputTokenLimit": 65536,
     "supportedGenerationMethods": ["generateContent", "countTokens"]},
    {"name": "models/gemini-4-live", "displayName": "Gemini 4 Live",
     "inputTokenLimit": 131072, "outputTokenLimit": 65536,
     "supportedGenerationMethods": ["generateContent", "bidiGenerateContent"]},
    {"name": "models/gemini-2.5-flash-native-audio-latest", "displayName": "Gemini 2.5 Flash Native Audio",
     "inputTokenLimit": 1048576, "outputTokenLimit": 65536,
     "supportedGenerationMethods": ["bidiGenerateContent"]},
    {"name": "models/gemini-3.1-flash-live-preview", "displayName": "Gemini 3.1 Flash Live Preview",
     "inputTokenLimit": 131072, "outputTokenLimit": 65536,
     "supportedActions": ["bidiGenerateContent"]},
    {"name": "models/gemini-3-pro-image", "displayName": "Gemini 3 Pro Image",
     "inputTokenLimit": 1048576, "outputTokenLimit": 32768,
     "supportedGenerationMethods": ["generateContent"]},
    {"name": "models/gemini-embedding-1", "displayName": "Gemini Embedding 1",
     "inputTokenLimit": 2048, "outputTokenLimit": 0,
     "supportedGenerationMethods": ["embedContent"]},
    {"name": "models/gemini-2.5-flash-preview-tts", "displayName": "Gemini 2.5 Flash Preview TTS",
     "inputTokenLimit": 8192, "outputTokenLimit": 16384,
     "supportedActions": ["generateSpeech"]}
  ]
}`

// Fixture shaped like a real ListVoices response (captured from the
// live API): snake_case fields, one classic named voice with full
// metadata, one generated lang-region-role voice, and one entry
// carrying only a resource name.
const listVoicesFixture = `{
  "voices": [
    {
      "id": "achernar",
      "type": "prebuilt",
      "display_name": "Achernar",
      "language_code": "en-US",
      "region_code": "US",
      "accent": "General American",
      "persona": "Storyteller & Narrator",
      "context": "Content & Media",
      "gender": "female",
      "pitch": "high",
      "description": "Soft, calm, and soothing voice with a higher pitch. Recommended for quiet or personal storytelling."
    },
    {
      "id": "en-us-advisor-1",
      "type": "prebuilt",
      "display_name": "Advisor 1",
      "language_code": "en-US",
      "region_code": "US",
      "accent": "General American",
      "persona": "Advisor",
      "context": "Customer Service",
      "gender": "male",
      "pitch": "medium",
      "description": "Clear, professional advisory voice."
    },
    {"name": "voices/Leda", "display_name": "Leda", "description": "Warm, gentle"}
  ],
  "nextPageToken": "tok123"
}`

func modelNames(list []Model) []string {
	out := make([]string, 0, len(list))
	for _, m := range list {
		out = append(out, m.Name)
	}
	return out
}

func voiceIDs(list []Voice) []string {
	out := make([]string, 0, len(list))
	for _, v := range list {
		out = append(out, v.ID)
	}
	return out
}

func TestParseListModelsClassifies(t *testing.T) {
	live, text, next, err := ParseListModels([]byte(listModelsFixture))
	if err != nil {
		t.Fatalf("ParseListModels: %v", err)
	}
	if next != "" {
		t.Errorf("nextPageToken = %q, want empty (fixture has no token)", next)
	}
	// Only bidiGenerateContent-capable models, sorted by name; the
	// text-only flash and the image model stay out.
	want := []string{
		"gemini-2.5-flash-native-audio-latest",
		"gemini-3.1-flash-live-preview",
		"gemini-4-live",
	}
	if got := modelNames(live); !reflect.DeepEqual(got, want) {
		t.Errorf("live models = %v, want %v", got, want)
	}
	// Text models: generateContent without bidiGenerateContent,
	// sorted by name. gemini-4-live also generates content but is
	// Live-capable, so it must not appear here; the embedding and
	// TTS-only models support neither method and stay out entirely.
	wantText := []string{
		"gemini-3-pro-image",
		"gemini-3.8-flash",
	}
	if got := modelNames(text); !reflect.DeepEqual(got, wantText) {
		t.Errorf("text models = %v, want %v", got, wantText)
	}
	// Metadata survives parsing, with the models/ prefix stripped.
	for _, m := range live {
		if m.Name == "gemini-4-live" {
			if m.DisplayName != "Gemini 4 Live" || m.InputTokenLimit != 131072 || m.OutputTokenLimit != 65536 {
				t.Errorf("gemini-4-live entry = %+v, metadata lost", m)
			}
		}
		if strings.HasPrefix(m.Name, "models/") {
			t.Errorf("name %q kept its models/ prefix", m.Name)
		}
	}
}

func TestParseListModelsErrorPayload(t *testing.T) {
	_, _, _, err := ParseListModels([]byte(`{"error": {"message": "API key not valid", "status": "INVALID_ARGUMENT"}}`))
	if err == nil || !strings.Contains(err.Error(), "API key not valid") {
		t.Fatalf("expected API error to surface, got %v", err)
	}
}

// The next-page token is read under both spellings: ListModels
// answers camelCase, the Voices API snake_case, and the parser must
// not care which one a given response used.
func TestParseListModelsNextPageToken(t *testing.T) {
	for _, fixture := range []string{
		`{"models": [], "nextPageToken": "camel-tok"}`,
		`{"models": [], "next_page_token": "snake-tok"}`,
	} {
		_, _, next, err := ParseListModels([]byte(fixture))
		if err != nil {
			t.Fatalf("ParseListModels(%s): %v", fixture, err)
		}
		if !strings.HasSuffix(next, "-tok") {
			t.Errorf("fixture %s: nextPageToken = %q, want a token", fixture, next)
		}
	}
}

func TestParseVoices(t *testing.T) {
	voices, next, err := ParseVoices([]byte(listVoicesFixture))
	if err != nil {
		t.Fatalf("ParseVoices: %v", err)
	}
	if next != "tok123" {
		t.Errorf("nextPageToken = %q, want tok123", next)
	}
	// Sorted by ID (byte order: "Leda" < "achernar" < "en-us-...");
	// Leda's ID is derived from its resource name.
	if got, want := voiceIDs(voices), []string{"Leda", "achernar", "en-us-advisor-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("voice IDs = %v, want %v", got, want)
	}
	byID := make(map[string]Voice, len(voices))
	for _, v := range voices {
		byID[v.ID] = v
	}
	// The full metadata of the real captured entry must land intact.
	a := byID["achernar"]
	if a.DisplayName != "Achernar" || a.LanguageCode != "en-US" || a.RegionCode != "US" ||
		a.Accent != "General American" || a.Persona != "Storyteller & Narrator" ||
		a.Context != "Content & Media" || a.Gender != "female" || a.Pitch != "high" ||
		!strings.Contains(a.Description, "Soft, calm, and soothing") {
		t.Errorf("achernar metadata lost: %+v", a)
	}
	// The generated voice keeps its own metadata too.
	g := byID["en-us-advisor-1"]
	if g.LanguageCode != "en-US" || g.Persona != "Advisor" || g.Gender != "male" || g.Pitch != "medium" {
		t.Errorf("generated voice metadata lost: %+v", g)
	}
	if byID["Leda"].DisplayName != "Leda" {
		t.Errorf("Leda display name lost: %+v", byID["Leda"])
	}
}

// The real Voices API spells the pagination field snake_case
// (next_page_token) — captured on-device after a refresh stopped at
// page 1 (exactly 1000 voices, nothing past en-ZA) because only the
// camelCase spelling was read.
func TestParseVoicesSnakeCaseToken(t *testing.T) {
	_, next, err := ParseVoices([]byte(`{"voices": [], "next_page_token": "snake-tok"}`))
	if err != nil {
		t.Fatalf("ParseVoices: %v", err)
	}
	if next != "snake-tok" {
		t.Errorf("nextPageToken = %q, want snake-tok", next)
	}
}

// Two-page ListVoices over HTTP: page 1 carries the snake_case
// token, page 2 is reached through it. The merged result must span
// both pages AND pass the ingest filter: the classic named voice
// and the page-2 Chinese voice are kept; the hyphenated non-Chinese
// voices on both pages are dropped.
func TestFetchVoicesPaginationAndFilter(t *testing.T) {
	page1 := `{"voices": [
		{"id": "achernar", "display_name": "Achernar", "language_code": "en-US", "gender": "female", "pitch": "high"},
		{"id": "en-us-advisor-1", "display_name": "Advisor 1", "language_code": "en-US", "gender": "male", "pitch": "medium"}
	], "next_page_token": "page2"}`
	page2 := `{"voices": [
		{"id": "zh-cn-assistant-1", "display_name": "Assistant 1", "language_code": "zh-CN", "gender": "female", "pitch": "medium"},
		{"id": "fr-fr-advisor-1", "display_name": "Advisor 1", "language_code": "fr-FR", "gender": "male", "pitch": "low"}
	]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("pageToken") == "page2" {
			_, _ = w.Write([]byte(page2))
			return
		}
		_, _ = w.Write([]byte(page1))
	}))
	defer srv.Close()

	voices, err := FetchVoices(context.Background(), srv.Client(), srv.URL, "test-key")
	if err != nil {
		t.Fatalf("FetchVoices: %v", err)
	}
	if got, want := voiceIDs(voices), []string{"achernar", "zh-cn-assistant-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("fetched voices = %v, want %v (page-2 zh voice kept, en/fr generated voices filtered)", got, want)
	}
}

// FetchModels follows the same pagination discipline: a Live model
// that only appears on page 2 must land in the result — and so must
// a text model from page 2, in its own list.
func TestFetchModelsPagination(t *testing.T) {
	page1 := `{"models": [
		{"name": "models/gemini-4-live", "displayName": "Gemini 4 Live",
		 "supportedGenerationMethods": ["bidiGenerateContent"]}
	], "next_page_token": "page2"}`
	page2 := `{"models": [
		{"name": "models/gemini-3.8-live", "displayName": "Gemini 3.8 Live",
		 "supportedGenerationMethods": ["bidiGenerateContent"]},
		{"name": "models/gemini-3.8-flash", "displayName": "Gemini 3.8 Flash",
		 "supportedGenerationMethods": ["generateContent", "countTokens"]}
	]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("pageToken") == "page2" {
			_, _ = w.Write([]byte(page2))
			return
		}
		_, _ = w.Write([]byte(page1))
	}))
	defer srv.Close()

	models, text, err := FetchModels(context.Background(), srv.Client(), srv.URL, "test-key")
	if err != nil {
		t.Fatalf("FetchModels: %v", err)
	}
	if got, want := modelNames(models), []string{"gemini-3.8-live", "gemini-4-live"}; !reflect.DeepEqual(got, want) {
		t.Errorf("fetched models = %v, want %v", got, want)
	}
	if got, want := modelNames(text), []string{"gemini-3.8-flash"}; !reflect.DeepEqual(got, want) {
		t.Errorf("fetched text models = %v, want %v", got, want)
	}
}

func TestMergeVoices(t *testing.T) {
	previous := []Voice{{ID: "Leda"}}
	fetched := []Voice{{ID: "Puck"}, {ID: "Aoede"}}

	got, stale := mergeVoices(fetched, nil, previous)
	if stale || !reflect.DeepEqual(got, fetched) {
		t.Errorf("success case: got %v stale=%v, want fetched list, stale=false", got, stale)
	}

	got, stale = mergeVoices(nil, errors.New("boom"), previous)
	if !stale || !reflect.DeepEqual(got, previous) {
		t.Errorf("failure case: got %v stale=%v, want previous list, stale=true", got, stale)
	}

	got, stale = mergeVoices([]Voice{}, nil, previous)
	if !stale || !reflect.DeepEqual(got, previous) {
		t.Errorf("empty case: got %v stale=%v, want previous list, stale=true", got, stale)
	}
}

func TestStoreDefaultsWithoutCache(t *testing.T) {
	s := NewStore(t.TempDir())
	c := s.Get()
	if c.Fetched {
		t.Error("defaults must report fetched=false")
	}
	if len(c.LiveModels) == 0 {
		t.Error("defaults must carry the seed Live-model list")
	}
	wantText := []string{
		"gemini-3-flash-preview",
		"gemini-3.6-flash",
		"gemini-flash-latest",
		"gemini-flash-lite-latest",
	}
	if got := modelNames(c.TextModels); !reflect.DeepEqual(got, wantText) {
		t.Errorf("default text models = %v, want seed list %v", got, wantText)
	}
	if got, want := voiceIDs(c.Voices), config.AvailableVoices(); !reflect.DeepEqual(got, want) {
		t.Errorf("default voices = %v, want built-in catalog %v", got, want)
	}
}

func TestStoreCacheRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := Catalog{
		FetchedAt:  "2026-12-09T23:50:00-08:00",
		Fetched:    true,
		LiveModels: []Model{{Name: "gemini-4-live", DisplayName: "Gemini 4 Live", InputTokenLimit: 131072, OutputTokenLimit: 65536}},
		TextModels: []Model{{Name: "gemini-3.8-flash", DisplayName: "Gemini 3.8 Flash"}, {Name: "gemini-flash-latest"}},
		Voices:     []Voice{{ID: "Leda", DisplayName: "Leda", Gender: "female", Pitch: "medium", LanguageCode: "en-US"}, {ID: "Aoede"}},
	}
	s := NewStore(dir)
	if err := s.save(want); err != nil {
		t.Fatalf("save: %v", err)
	}

	// A fresh store over the same directory must read the cache back.
	got := NewStore(dir).Get()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("round trip mismatch:\n got %+v\nwant %+v", got, want)
	}
}

func TestStoreCacheWithoutTextModelsBackfillsSeeds(t *testing.T) {
	dir := t.TempDir()
	// A cache written by an older build: Live models and voices, but
	// no text_models field at all. The decider dropdowns must still
	// have something to show — the seed list — until the next
	// refresh replaces it with the fetched one.
	old := Catalog{
		Fetched:    true,
		LiveModels: []Model{{Name: "gemini-4-live"}},
		Voices:     []Voice{{ID: "Leda"}},
	}
	s := NewStore(dir)
	if err := s.save(old); err != nil {
		t.Fatalf("save: %v", err)
	}
	got := NewStore(dir).Get()
	if want := modelNames(Defaults().TextModels); !reflect.DeepEqual(modelNames(got.TextModels), want) {
		t.Errorf("backfilled text models = %v, want seed list %v", modelNames(got.TextModels), want)
	}
	if got, want := voiceIDs(got.Voices), []string{"Leda"}; !reflect.DeepEqual(got, want) {
		t.Errorf("cached voices = %v, want %v (backfill must not touch them)", got, want)
	}
}

func TestRefreshRequiresAPIKey(t *testing.T) {
	_, err := NewStore(t.TempDir()).Refresh(context.Background(), "  ", "", "")
	if err == nil || !strings.Contains(err.Error(), "api key") {
		t.Fatalf("expected api-key error, got %v", err)
	}
}

func TestLookupVoiceDisplayName(t *testing.T) {
	dir := t.TempDir()
	cached := Catalog{
		Fetched:    true,
		LiveModels: []Model{{Name: "gemini-4-live"}},
		Voices: []Voice{
			{ID: "zh-cn-techagent-1", DisplayName: "Tech Advisor 1", LanguageCode: "zh-CN"},
			{ID: "leda", DisplayName: "Leda", LanguageCode: "en-US"},
			{ID: "Aoede"},
		},
	}
	if err := NewStore(dir).save(cached); err != nil {
		t.Fatalf("save: %v", err)
	}

	if got := LookupVoiceDisplayName(dir, "zh-cn-techagent-1"); got != "Tech Advisor 1" {
		t.Errorf("zh voice display name = %q, want %q", got, "Tech Advisor 1")
	}
	// Config stores classics capitalized; the API lists them
	// lowercase. Matching must ignore case.
	if got := LookupVoiceDisplayName(dir, "Leda"); got != "Leda" {
		t.Errorf("classic display name = %q, want %q", got, "Leda")
	}
	// No display name in catalog -> the ID itself.
	if got := LookupVoiceDisplayName(dir, "Aoede"); got != "Aoede" {
		t.Errorf("unnamed voice = %q, want ID %q", got, "Aoede")
	}
	// Unknown voice -> the ID itself.
	if got := LookupVoiceDisplayName(dir, "no-such-voice"); got != "no-such-voice" {
		t.Errorf("unknown voice = %q, want ID", got)
	}
	// No cache file at all -> defaults, still resolves to the ID.
	if got := LookupVoiceDisplayName(t.TempDir(), "zh-cn-techagent-1"); got != "zh-cn-techagent-1" {
		t.Errorf("no-cache lookup = %q, want ID", got)
	}
}
