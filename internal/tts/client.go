// Package tts implements a lightweight streaming client for OpenAI-compatible
// /v1/audio/speech endpoints (such as self-hosted Kokoro-FastAPI, OpenedAI-Speech,
// or Sherpa-ONNX HTTP gateways), emitting 24kHz S16_LE mono PCM chunks suitable
// for direct playback through Xiaoya's audio.Playback pipeline.
package tts

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	TargetSampleRate = 24000
	pcmChunkBytes    = 1920 // 40ms @ 24kHz S16_LE mono
)

// Request describes one TTS synthesis request.
type Request struct {
	BaseURL string
	APIKey  string
	Model   string
	Voice   string
	Format  string  // "pcm" (default, 24kHz S16_LE mono) or "wav"
	Speed   float64 // 0.25..4.0, default 1.0
	Text    string
}

// Client calls an OpenAI-compatible TTS HTTP server.
type Client struct {
	HTTPClient *http.Client
}

// NewClient creates a TTS client with sensible transport defaults.
func NewClient() *Client {
	return &Client{
		HTTPClient: &http.Client{
			Timeout: 45 * time.Second,
		},
	}
}

type speechPayload struct {
	Model          string  `json:"model"`
	Input          string  `json:"input"`
	Voice          string  `json:"voice"`
	ResponseFormat string  `json:"response_format"`
	Speed          float64 `json:"speed,omitempty"`
}

// SynthesizeStream requests audio from the TTS endpoint and streams 24kHz
// S16_LE mono PCM chunks into onPCM as bytes arrive.
func (c *Client) SynthesizeStream(ctx context.Context, req Request, onPCM func(pcm24k []byte) error) error {
	text := strings.TrimSpace(req.Text)
	if text == "" {
		return errors.New("tts: empty text")
	}
	baseURL := strings.TrimSpace(req.BaseURL)
	if baseURL == "" {
		return errors.New("tts: base_url not configured")
	}
	format := strings.ToLower(strings.TrimSpace(req.Format))
	if format == "" {
		format = "pcm"
	}
	if format != "pcm" && format != "wav" {
		return fmt.Errorf("tts: unsupported format %q (use pcm or wav)", format)
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = "kokoro"
	}
	voice := strings.TrimSpace(req.Voice)
	if voice == "" {
		voice = "zf_xiaoxiao"
	}
	speed := req.Speed
	if speed <= 0 {
		speed = 1.0
	}

	body, err := json.Marshal(speechPayload{
		Model:          model,
		Input:          text,
		Voice:          voice,
		ResponseFormat: format,
		Speed:          speed,
	})
	if err != nil {
		return err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("tts: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if key := strings.TrimSpace(req.APIKey); key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}

	hc := c.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(httpReq)
	if err != nil {
		return fmt.Errorf("tts: request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("tts: server returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	if format == "wav" {
		return streamWAV(resp.Body, onPCM)
	}
	return streamRawPCM24k(resp.Body, onPCM)
}

func streamRawPCM24k(r io.Reader, onPCM func([]byte) error) error {
	buf := make([]byte, pcmChunkBytes)
	var carry byte
	hasCarry := false
	total := 0

	for {
		n, err := r.Read(buf)
		if n > 0 {
			var chunk []byte
			if hasCarry {
				chunk = make([]byte, n+1)
				chunk[0] = carry
				copy(chunk[1:], buf[:n])
				hasCarry = false
			} else {
				chunk = buf[:n]
			}
			if len(chunk)%2 != 0 {
				carry = chunk[len(chunk)-1]
				hasCarry = true
				chunk = chunk[:len(chunk)-1]
			}
			if len(chunk) > 0 {
				out := make([]byte, len(chunk))
				copy(out, chunk)
				total += len(out)
				if cbErr := onPCM(out); cbErr != nil {
					return cbErr
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("tts: read stream: %w", err)
		}
	}
	if total == 0 {
		return errors.New("tts: server returned empty audio")
	}
	return nil
}

// streamWAV reads a PCM WAV response, downmixes multi-channel to mono, and
// linearly resamples to 24kHz S16_LE if the source sample rate differs.
func streamWAV(r io.Reader, onPCM func([]byte) error) error {
	data, err := io.ReadAll(io.LimitReader(r, 32*1024*1024))
	if err != nil {
		return fmt.Errorf("tts: read wav: %w", err)
	}
	if len(data) < 44 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return errors.New("tts: invalid wav header")
	}

	var channels uint16
	var sampleRate uint32
	var bitsPerSample uint16
	var pcmData []byte

	pos := 12
	for pos+8 <= len(data) {
		chunkID := string(data[pos : pos+4])
		chunkSize := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		pos += 8
		if chunkSize < 0 || pos+chunkSize > len(data) {
			if chunkID == "data" && pos < len(data) {
				pcmData = data[pos:]
			}
			break
		}
		switch chunkID {
		case "fmt ":
			if chunkSize >= 16 {
				audioFmt := binary.LittleEndian.Uint16(data[pos : pos+2])
				if audioFmt != 1 {
					return fmt.Errorf("tts: unsupported wav format %d (need PCM=1)", audioFmt)
				}
				channels = binary.LittleEndian.Uint16(data[pos+2 : pos+4])
				sampleRate = binary.LittleEndian.Uint32(data[pos+4 : pos+8])
				bitsPerSample = binary.LittleEndian.Uint16(data[pos+14 : pos+16])
			}
		case "data":
			pcmData = data[pos : pos+chunkSize]
		}
		pos += chunkSize
		if chunkSize%2 == 1 {
			pos++
		}
	}
	if len(pcmData) == 0 || sampleRate == 0 || channels == 0 || bitsPerSample != 16 {
		return fmt.Errorf("tts: unsupported wav params (rate=%d ch=%d bits=%d len=%d)",
			sampleRate, channels, bitsPerSample, len(pcmData))
	}

	frameBytes := int(channels) * 2
	nFrames := len(pcmData) / frameBytes
	if nFrames == 0 {
		return errors.New("tts: empty wav data")
	}

	// Fast path: already 24kHz mono S16_LE.
	if sampleRate == TargetSampleRate && channels == 1 {
		for off := 0; off < nFrames*2; off += pcmChunkBytes {
			end := off + pcmChunkBytes
			if end > nFrames*2 {
				end = nFrames * 2
			}
			chunk := make([]byte, end-off)
			copy(chunk, pcmData[off:end])
			if err := onPCM(chunk); err != nil {
				return err
			}
		}
		return nil
	}

	// Downmix to mono int16.
	mono := make([]int16, nFrames)
	for i := 0; i < nFrames; i++ {
		var sum int32
		base := i * frameBytes
		for ch := 0; ch < int(channels); ch++ {
			sum += int32(int16(binary.LittleEndian.Uint16(pcmData[base+ch*2 : base+ch*2+2])))
		}
		mono[i] = int16(sum / int32(channels))
	}

	// Linear resample to 24kHz.
	outFrames := int(uint64(nFrames) * uint64(TargetSampleRate) / uint64(sampleRate))
	if outFrames == 0 {
		return errors.New("tts: resampled wav is empty")
	}
	outBytes := make([]byte, outFrames*2)
	ratio := float64(sampleRate) / float64(TargetSampleRate)
	for i := 0; i < outFrames; i++ {
		srcPos := float64(i) * ratio
		idx := int(srcPos)
		frac := srcPos - float64(idx)
		s0 := float64(mono[idx])
		s1 := s0
		if idx+1 < nFrames {
			s1 = float64(mono[idx+1])
		}
		v := int16(s0 + (s1-s0)*frac)
		binary.LittleEndian.PutUint16(outBytes[i*2:i*2+2], uint16(v))
	}

	for off := 0; off < len(outBytes); off += pcmChunkBytes {
		end := off + pcmChunkBytes
		if end > len(outBytes) {
			end = len(outBytes)
		}
		if err := onPCM(outBytes[off:end]); err != nil {
			return err
		}
	}
	return nil
}
