package catalog

import (
	"context"
	"errors"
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
     "supportedGenerationMethods": ["generateContent"]}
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
	live, err := ParseListModels([]byte(listModelsFixture))
	if err != nil {
		t.Fatalf("ParseListModels: %v", err)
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
	_, err := ParseListModels([]byte(`{"error": {"message": "API key not valid", "status": "INVALID_ARGUMENT"}}`))
	if err == nil || !strings.Contains(err.Error(), "API key not valid") {
		t.Fatalf("expected API error to surface, got %v", err)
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

func TestRefreshRequiresAPIKey(t *testing.T) {
	_, err := NewStore(t.TempDir()).Refresh(context.Background(), "  ", "", "")
	if err == nil || !strings.Contains(err.Error(), "api key") {
		t.Fatalf("expected api-key error, got %v", err)
	}
}
