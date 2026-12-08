// Package kws manages the offline sherpa-onnx keyword-spotting helper (xiaoya-kws).
package kws

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	DefaultBinPath   = "/data/bin/xiaoya-kws"
	DefaultLibDir    = "/data/lib"
	DefaultModelDir  = "/data/kws"
	DefaultKeywords  = "x iǎo y ǎ x iǎo y ǎ @小雅小雅\nx iáo y ǎ x iáo y ǎ @小雅小雅"
	keywordsTmpPath  = "/tmp/xiaoya-keywords.txt"
	wakeCooldown     = 2500 * time.Millisecond
)

type Config struct {
	Enabled   bool
	BinPath   string
	LibDir    string
	ModelDir  string
	Keywords  string
	Score     float64
	Threshold float64
	Threads   int
}

type Status struct {
	Enabled         bool   `json:"enabled"`
	Available       bool   `json:"available"`
	Running         bool   `json:"running"`
	Ready           bool   `json:"ready"`
	LastKeyword     string `json:"last_keyword,omitempty"`
	LastTriggeredAt string `json:"last_triggered_at,omitempty"`
	LastError       string `json:"last_error,omitempty"`
}

type kwsEvent struct {
	Ready   bool   `json:"ready"`
	Keyword string `json:"keyword"`
}

type Spotter struct {
	mu              sync.Mutex
	cfg             Config
	onWake          func(keyword string)
	available       bool
	running         bool
	ready           bool
	lastKeyword     string
	lastTriggeredAt time.Time
	lastError       string

	pcmCh     chan []byte
	restartCh chan struct{}
	stopCh    chan struct{}
	doneCh    chan struct{}
	once      sync.Once
}

func NewSpotter(cfg Config, onWake func(keyword string)) *Spotter {
	cfg = normalizeConfig(cfg)
	s := &Spotter{
		cfg:       cfg,
		onWake:    onWake,
		available: checkAvailable(cfg),
		pcmCh:     make(chan []byte, 32),
		restartCh: make(chan struct{}, 1),
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	return s
}

func (s *Spotter) Start() {
	go s.loop()
}

func (s *Spotter) Stop() {
	s.once.Do(func() {
		close(s.stopCh)
	})
	<-s.doneCh
}

// Feed pushes 16kHz S16_LE mono PCM to the spotter without ever blocking the caller.
func (s *Spotter) Feed(pcm16k []byte) {
	if len(pcm16k) == 0 {
		return
	}
	s.mu.Lock()
	active := s.cfg.Enabled && s.available && s.running && s.ready
	s.mu.Unlock()
	if !active {
		return
	}

	cp := make([]byte, len(pcm16k))
	copy(cp, pcm16k)
	select {
	case s.pcmCh <- cp:
	default:
		// Drop if KWS consumer falls behind so audio.Capture never stalls.
	}
}

func (s *Spotter) UpdateConfig(cfg Config) {
	cfg = normalizeConfig(cfg)
	s.mu.Lock()
	changed := s.cfg != cfg
	s.cfg = cfg
	s.available = checkAvailable(cfg)
	s.mu.Unlock()

	if changed {
		select {
		case s.restartCh <- struct{}{}:
		default:
		}
	}
}

func (s *Spotter) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{
		Enabled:     s.cfg.Enabled,
		Available:   s.available,
		Running:     s.running,
		Ready:       s.ready,
		LastKeyword: s.lastKeyword,
		LastError:   s.lastError,
	}
	if !s.lastTriggeredAt.IsZero() {
		st.LastTriggeredAt = s.lastTriggeredAt.Format("15:04:05")
	}
	return st
}

func (s *Spotter) loop() {
	defer close(s.doneCh)
	for {
		select {
		case <-s.stopCh:
			return
		default:
		}

		s.mu.Lock()
		cfg := s.cfg
		avail := checkAvailable(cfg)
		s.available = avail
		if !cfg.Enabled || !avail {
			s.running = false
			s.ready = false
			if cfg.Enabled && !avail {
				s.lastError = "未检测到离线唤醒模型 (/data/bin/xiaoya-kws 或 /data/kws)"
			} else {
				s.lastError = ""
			}
			s.mu.Unlock()

			select {
			case <-s.stopCh:
				return
			case <-s.restartCh:
			case <-time.After(3 * time.Second):
			}
			continue
		}
		s.mu.Unlock()

		if err := s.runOnce(cfg); err != nil {
			s.mu.Lock()
			s.lastError = err.Error()
			s.mu.Unlock()
		}

		select {
		case <-s.stopCh:
			return
		case <-s.restartCh:
		case <-time.After(2 * time.Second):
		}
	}
}

func (s *Spotter) runOnce(cfg Config) error {
	kwData := NormalizeKeywords(cfg.Keywords)
	if err := os.WriteFile(keywordsTmpPath, []byte(kwData), 0o644); err != nil {
		return fmt.Errorf("write keywords file: %w", err)
	}

	cmd := exec.Command(
		cfg.BinPath,
		"--model-dir", cfg.ModelDir,
		"--keywords-file", keywordsTmpPath,
		"--score", fmt.Sprintf("%.2f", cfg.Score),
		"--threshold", fmt.Sprintf("%.2f", cfg.Threshold),
		"--threads", fmt.Sprintf("%d", cfg.Threads),
	)
	cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+cfg.LibDir)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}

	// Drain any stale queued PCM before marking ready.
	for {
		select {
		case <-s.pcmCh:
		default:
			goto drained
		}
	}
drained:
	s.mu.Lock()
	s.running = true
	s.ready = false
	s.lastError = ""
	s.mu.Unlock()

	procDone := make(chan struct{})
	defer func() {
		close(procDone)
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		s.mu.Lock()
		s.running = false
		s.ready = false
		s.mu.Unlock()
	}()

	// Forward stop/restart to process teardown.
	go func() {
		select {
		case <-s.stopCh:
		case <-s.restartCh:
		case <-procDone:
			return
		}
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}()

	// Writer goroutine feeding PCM chunks to stdin.
	go func() {
		for {
			select {
			case <-procDone:
				return
			case chunk := <-s.pcmCh:
				if _, werr := stdin.Write(chunk); werr != nil {
					return
				}
			}
		}
	}()

	// Capture stderr tail for diagnostics.
	var errMu sync.Mutex
	var errMsg string
	go func() {
		b, _ := io.ReadAll(io.LimitReader(stderr, 2048))
		if msg := strings.TrimSpace(string(b)); msg != "" {
			errMu.Lock()
			errMsg = msg
			errMu.Unlock()
		}
	}()

	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		ev, ok := ParseEventLine(line)
		if !ok {
			continue
		}
		if ev.Ready {
			log.Printf("kws ready (keywords=%q)", strings.ReplaceAll(strings.TrimSpace(kwData), "\n", "; "))
			s.mu.Lock()
			s.ready = true
			s.mu.Unlock()
		}
		if ev.Keyword != "" {
			s.handleTrigger(ev.Keyword)
		}
	}

	errMu.Lock()
	em := errMsg
	errMu.Unlock()
	if em != "" {
		return fmt.Errorf("xiaoya-kws exited: %s", em)
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return nil
}

func (s *Spotter) handleTrigger(kw string) {
	now := time.Now()
	s.mu.Lock()
	if !s.lastTriggeredAt.IsZero() && now.Sub(s.lastTriggeredAt) < wakeCooldown {
		s.mu.Unlock()
		return
	}
	s.lastKeyword = kw
	s.lastTriggeredAt = now
	cb := s.onWake
	s.mu.Unlock()

	if cb != nil {
		cb(kw)
	}
}

func ParseEventLine(line string) (kwsEvent, bool) {
	var ev kwsEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return ev, false
	}
	return ev, true
}

func NormalizeKeywords(raw string) string {
	var out []string
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return DefaultKeywords + "\n"
	}
	return strings.Join(out, "\n") + "\n"
}

func normalizeConfig(c Config) Config {
	if c.BinPath == "" {
		c.BinPath = DefaultBinPath
	}
	if c.LibDir == "" {
		c.LibDir = DefaultLibDir
	}
	if c.ModelDir == "" {
		c.ModelDir = DefaultModelDir
	}
	if strings.TrimSpace(c.Keywords) == "" {
		c.Keywords = DefaultKeywords
	}
	if c.Score <= 0 {
		c.Score = 1.5
	}
	if c.Threshold <= 0 {
		c.Threshold = 0.25
	}
	if c.Threads < 1 {
		c.Threads = 2
	} else if c.Threads > 4 {
		c.Threads = 4
	}
	return c
}

func checkAvailable(c Config) bool {
	if _, err := os.Stat(c.BinPath); err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(c.ModelDir, "tokens.txt")); err != nil {
		return false
	}
	return true
}
