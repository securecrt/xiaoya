package tts

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSynthesizeStreamPCM(t *testing.T) {
	// Return 2400 bytes of PCM in odd-sized chunks to test 2-byte sample alignment.
	want := make([]byte, 2400)
	for i := range want {
		want[i] = byte(i & 0xff)
	}
	var gotAuth string
	var gotPayload speechPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(want[:777])
		_, _ = w.Write(want[777:])
	}))
	defer srv.Close()

	cl := NewClient()
	var got []byte
	err := cl.SynthesizeStream(context.Background(), Request{
		BaseURL: srv.URL,
		APIKey:  "secret-token",
		Model:   "kokoro",
		Voice:   "zf_xiaoxiao",
		Format:  "pcm",
		Speed:   1.1,
		Text:    "测试语音播报",
	}, func(chunk []byte) error {
		if len(chunk)%2 != 0 {
			t.Fatalf("odd pcm chunk len=%d", len(chunk))
		}
		got = append(got, chunk...)
		return nil
	})
	if err != nil {
		t.Fatalf("SynthesizeStream: %v", err)
	}
	if gotAuth != "Bearer secret-token" {
		t.Fatalf("auth=%q want Bearer secret-token", gotAuth)
	}
	if gotPayload.Input != "测试语音播报" || gotPayload.Voice != "zf_xiaoxiao" || gotPayload.ResponseFormat != "pcm" {
		t.Fatalf("unexpected payload: %+v", gotPayload)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("pcm bytes mismatch: got %d want %d", len(got), len(want))
	}
}

func TestSynthesizeStreamWAVResample(t *testing.T) {
	// Build a minimal 16kHz mono 16-bit WAV with 160 samples (10ms -> 240 samples @ 24kHz).
	const srcRate = 16000
	const nSamples = 160
	dataLen := nSamples * 2
	var wav bytes.Buffer
	wav.WriteString("RIFF")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(36+dataLen))
	wav.WriteString("WAVE")
	wav.WriteString("fmt ")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(16))
	_ = binary.Write(&wav, binary.LittleEndian, uint16(1))       // PCM
	_ = binary.Write(&wav, binary.LittleEndian, uint16(1))       // mono
	_ = binary.Write(&wav, binary.LittleEndian, uint32(srcRate)) // 16kHz
	_ = binary.Write(&wav, binary.LittleEndian, uint32(srcRate*2))
	_ = binary.Write(&wav, binary.LittleEndian, uint16(2))
	_ = binary.Write(&wav, binary.LittleEndian, uint16(16))
	wav.WriteString("data")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(dataLen))
	for i := 0; i < nSamples; i++ {
		_ = binary.Write(&wav, binary.LittleEndian, int16(1000))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(wav.Bytes())
	}))
	defer srv.Close()

	cl := NewClient()
	var got []byte
	err := cl.SynthesizeStream(context.Background(), Request{
		BaseURL: srv.URL,
		Format:  "wav",
		Text:    "hello",
	}, func(chunk []byte) error {
		got = append(got, chunk...)
		return nil
	})
	if err != nil {
		t.Fatalf("SynthesizeStream wav: %v", err)
	}
	if len(got) != 240*2 {
		t.Fatalf("got %d bytes, want %d (240 samples @ 24kHz)", len(got), 240*2)
	}
}
