package music

import (
	"context"
	"io"
	"log"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	"xiaoya-ai/internal/executil"
)

// StreamPlayer pulls the 48kHz stereo S16_LE PCM stream from sodam-svc's
// /stream.pcm endpoint and pipes it to a dedicated PulseAudio pacat process.
// Keeping this separate from audio.Playback (24kHz mono Gemini TTS) lets music
// and voice playback stay completely decoupled.
type StreamPlayer struct {
	mu       sync.Mutex
	active   bool
	baseURL  string
	cancel   context.CancelFunc
	doneCh   chan struct{}
	hardware bool
}

func NewStreamPlayer(hardwareEnabled bool) *StreamPlayer {
	return &StreamPlayer{hardware: hardwareEnabled}
}

// Start begins streaming from baseURL/stream.pcm. Calling Start when already
// streaming from the same URL is a no-op.
func (p *StreamPlayer) Start(baseURL string) {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" || !p.hardware {
		return
	}
	p.mu.Lock()
	if p.active && p.baseURL == u {
		p.mu.Unlock()
		return
	}
	prevCancel := p.cancel
	prevDone := p.doneCh
	p.active = false
	p.cancel = nil
	p.doneCh = nil
	p.mu.Unlock()

	if prevCancel != nil {
		prevCancel()
		if prevDone != nil {
			<-prevDone
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	p.mu.Lock()
	p.active = true
	p.baseURL = u
	p.cancel = cancel
	p.doneCh = done
	p.mu.Unlock()

	go p.run(ctx, u, done)
}

// Stop terminates the HTTP stream and kills pacat immediately.
func (p *StreamPlayer) Stop() {
	p.mu.Lock()
	cancel := p.cancel
	done := p.doneCh
	p.active = false
	p.cancel = nil
	p.doneCh = nil
	p.mu.Unlock()

	if cancel != nil {
		cancel()
		if done != nil {
			<-done
		}
	}
}

func (p *StreamPlayer) IsActive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active
}

func (p *StreamPlayer) run(ctx context.Context, baseURL string, done chan struct{}) {
	defer close(done)
	streamURL := baseURL + "/stream.pcm"
	client := &http.Client{}

	for {
		if ctx.Err() != nil {
			return
		}
		if err := p.streamOnce(ctx, client, streamURL); err != nil && ctx.Err() == nil {
			log.Printf("music stream error (%s): %v", streamURL, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(1 * time.Second):
		}
	}
}

func (p *StreamPlayer) streamOnce(ctx context.Context, client *http.Client, streamURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	pacatPath := executil.Resolve("pacat")
	cmd := exec.CommandContext(ctx, pacatPath,
		"--playback",
		"--format=s16le",
		"--rate=48000",
		"--channels=2",
		"--latency-msec=120",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}

	buf := make([]byte, 8192)
	_, copyErr := io.CopyBuffer(stdin, resp.Body, buf)
	_ = stdin.Close()
	_ = cmd.Wait()
	return copyErr
}
