package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"xiaoya-ai/internal/gemini"
	"xiaoya-ai/internal/music"
)

func (c *Controller) MusicClient() *music.Client {
	return c.musicClient
}

// noteMusicQueueStarted records the queue generation a successful
// play action claimed on the service. syncMusicPlaybackEnd releases
// the local stream player only when the service reports THIS
// generation as stopped — a handshake, not a timing guess.
func (c *Controller) noteMusicQueueStarted(gen uint64) {
	c.mu.Lock()
	c.musicPausedByConv = false
	if gen != 0 {
		c.musicQueueGen = gen
	}
	c.mu.Unlock()
}

func (c *Controller) MusicPlayQuery(ctx context.Context, query string) error {
	if !c.musicClient.Configured() {
		return fmt.Errorf("未配置音乐服务地址")
	}
	gen, err := c.musicClient.PlayQuery(ctx, query)
	if err != nil {
		return err
	}
	c.noteMusicQueueStarted(gen)
	c.musicPlayer.Start(c.musicClient.URL())
	return nil
}

func (c *Controller) MusicPlaySingleQuery(ctx context.Context, query string) error {
	if !c.musicClient.Configured() {
		return fmt.Errorf("未配置音乐服务地址")
	}
	tracks, err := c.musicClient.Search(ctx, query)
	if err != nil {
		return err
	}
	if len(tracks) == 0 {
		return fmt.Errorf("未找到匹配的歌曲")
	}
	return c.MusicPlayTracks(ctx, tracks[:1], 0)
}

func (c *Controller) MusicPlayTracks(ctx context.Context, tracks []music.Track, index int) error {
	if !c.musicClient.Configured() {
		return fmt.Errorf("未配置音乐服务地址")
	}
	gen, err := c.musicClient.PlayTracks(ctx, tracks, index)
	if err != nil {
		return err
	}
	c.noteMusicQueueStarted(gen)
	c.musicPlayer.Start(c.musicClient.URL())
	return nil
}

// pauseMusicPlayback stops the local PCM stream and asynchronously asks
// sodam-svc to pause. Callers own musicPausedByConv because only the caller
// knows whether playback should auto-resume afterwards.
func (c *Controller) pauseMusicPlayback() bool {
	if c.musicPlayer == nil || !c.musicPlayer.IsActive() {
		return false
	}
	c.musicPlayer.Stop()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = c.musicClient.Pause(ctx)
	}()
	return true
}

func (c *Controller) MusicPause(ctx context.Context) error {
	c.mu.Lock()
	c.musicPausedByConv = false
	c.mu.Unlock()
	c.musicPlayer.Stop()
	if !c.musicClient.Configured() {
		return fmt.Errorf("未配置音乐服务地址")
	}
	return c.musicClient.Pause(ctx)
}

// stoppedQueueIndex reports the queue entry to restart when the
// service is fully stopped. sodam-svc's /resume only un-pauses a
// paused stream; after /stop it is a no-op (returns ok, stays
// stopped), so "play" must re-start the current queue entry —
// the same thing /next does implicitly by advancing.
func stoppedQueueIndex(st music.Status) (int, bool) {
	if st.State != "stopped" || st.QueueLen <= 0 {
		return 0, false
	}
	idx := st.QueueIndex
	if idx < 0 {
		idx = 0
	}
	if idx >= st.QueueLen {
		idx = st.QueueLen - 1
	}
	return idx, true
}

func (c *Controller) MusicResume(ctx context.Context) error {
	if !c.musicClient.Configured() {
		return fmt.Errorf("未配置音乐服务地址")
	}
	if st, err := c.musicClient.Status(ctx); err == nil {
		if idx, stopped := stoppedQueueIndex(st); stopped {
			if err := c.musicClient.PlayIndex(ctx, idx); err != nil {
				return err
			}
		} else if st.State == "stopped" {
			return fmt.Errorf("暂无播放队列")
		} else if err := c.musicClient.Resume(ctx); err != nil {
			return err
		}
	} else if err := c.musicClient.Resume(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	c.musicPausedByConv = false
	c.mu.Unlock()
	c.musicPlayer.Start(c.musicClient.URL())
	return nil
}

func (c *Controller) MusicStop(ctx context.Context) error {
	c.mu.Lock()
	c.musicPausedByConv = false
	c.mu.Unlock()
	c.musicPlayer.Stop()
	if !c.musicClient.Configured() {
		return fmt.Errorf("未配置音乐服务地址")
	}
	return c.musicClient.Stop(ctx)
}

// MusicPlayIndex plays a queue entry by index. Like every other
// play path it must start the local stream player: telling only
// sodam-svc to play leaves the speaker silent and, worse, the
// wake-time pause (keyed on the local player being active) never
// fires.
func (c *Controller) MusicPlayIndex(ctx context.Context, index int) error {
	if !c.musicClient.Configured() {
		return fmt.Errorf("未配置音乐服务地址")
	}
	if err := c.musicClient.PlayIndex(ctx, index); err != nil {
		return err
	}
	c.mu.Lock()
	c.musicPausedByConv = false
	c.mu.Unlock()
	c.musicPlayer.Start(c.musicClient.URL())
	return nil
}

func (c *Controller) MusicNext(ctx context.Context) error {
	if !c.musicClient.Configured() {
		return fmt.Errorf("未配置音乐服务地址")
	}
	if err := c.musicClient.Next(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	c.musicPausedByConv = false
	c.mu.Unlock()
	c.musicPlayer.Start(c.musicClient.URL())
	return nil
}

func (c *Controller) MusicPrev(ctx context.Context) error {
	if !c.musicClient.Configured() {
		return fmt.Errorf("未配置音乐服务地址")
	}
	if err := c.musicClient.Prev(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	c.musicPausedByConv = false
	c.mu.Unlock()
	c.musicPlayer.Start(c.musicClient.URL())
	return nil
}

func (c *Controller) MusicModes(ctx context.Context) ([]music.SceneMode, error) {
	if !c.musicClient.Configured() {
		return nil, fmt.Errorf("未配置音乐服务地址")
	}
	return c.musicClient.Modes(ctx)
}

// musicModeNames returns the current mode names for the decider
// prompt, cached briefly: the catalog lives on the service and
// changes rarely, and the decider can only route a scene request
// ("我在洗澡") to a mode it knows exists. A failed refresh falls
// back to the last good list.
func (c *Controller) musicModeNames(ctx context.Context) []string {
	c.mu.Lock()
	if len(c.musicModesCache) > 0 && time.Since(c.musicModesCacheAt) < 10*time.Minute {
		names := c.musicModesCache
		c.mu.Unlock()
		return names
	}
	c.mu.Unlock()
	modes, err := c.musicClient.Modes(ctx)
	if err != nil || len(modes) == 0 {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.musicModesCache
	}
	names := make([]string, 0, len(modes))
	for _, m := range modes {
		if m.Text != "" {
			names = append(names, m.Text)
		}
	}
	c.mu.Lock()
	c.musicModesCache = names
	c.musicModesCacheAt = time.Now()
	c.mu.Unlock()
	return names
}

// MusicPlayScheduled plays what a scheduled play_music task asks
// for. In that context the text names a scene first: if the
// service has a mode by that name, it plays as an endless radio.
// Only when the service itself reports no such mode (404) does
// the text fall back to a keyword search — mode-name resolution
// belongs to the service; nothing is guessed from the text here.
func (c *Controller) MusicPlayScheduled(ctx context.Context, text string) error {
	if !c.musicClient.Configured() {
		return fmt.Errorf("未配置音乐服务地址")
	}
	if _, _, err := c.MusicPlayMode(ctx, text); err != nil {
		var httpErr *music.HTTPError
		if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusNotFound {
			return err
		}
	} else {
		return nil
	}
	return c.MusicPlayQuery(ctx, text)
}

func (c *Controller) MusicPlayMode(ctx context.Context, mode string) (string, int, error) {
	if !c.musicClient.Configured() {
		return "", 0, fmt.Errorf("未配置音乐服务地址")
	}
	matched, count, gen, err := c.musicClient.PlayMode(ctx, mode)
	if err != nil {
		return "", 0, err
	}
	c.noteMusicQueueStarted(gen)
	c.musicPlayer.Start(c.musicClient.URL())
	return matched, count, nil
}

func (c *Controller) toolControlMusic(args map[string]any) (string, gemini.ToolResult) {
	if !c.musicClient.Configured() {
		return "control_music · 未配置服务", gemini.ToolResult{Response: map[string]any{
			"error": "尚未配置汽水音乐服务地址，请在管理后台配置后再试。",
		}}
	}

	action, _ := args["action"].(string)
	action = strings.ToLower(strings.TrimSpace(action))
	query, _ := args["query"].(string)
	query = strings.TrimSpace(query)

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	switch action {
	case "play":
		if query == "" {
			matched, count, err := c.MusicPlayMode(ctx, "个性推荐")
			if err != nil {
				log.Printf("tool control_music(play default radio) failed: %v", err)
				return "control_music · 推荐电台失败", gemini.ToolResult{Response: map[string]any{
					"error": "点歌失败，请确认音乐服务已登录并正常运行。",
				}}
			}
			c.requestSessionEnd()
			return "control_music · " + matched, gemini.ToolResult{Response: map[string]any{
				"ok":      true,
				"mode":    matched,
				"count":   count,
				"message": fmt.Sprintf("已为你开启「%s」电台播放音乐，简短确认一句即可，随后对话会自动结束。", matched),
			}}
		}
		single, _ := args["single"].(bool)
		var playErr error
		if single {
			playErr = c.MusicPlaySingleQuery(ctx, query)
		} else {
			playErr = c.MusicPlayQuery(ctx, query)
		}
		if playErr != nil {
			log.Printf("tool control_music(play %q single=%v) failed: %v", query, single, playErr)
			return "control_music · 播放失败", gemini.ToolResult{Response: map[string]any{
				"error": "点歌失败，请确认音乐服务已登录并正常运行。",
			}}
		}
		c.requestSessionEnd()
		if single {
			return "control_music · 单曲播放 " + query, gemini.ToolResult{Response: map[string]any{
				"ok":      true,
				"message": fmt.Sprintf("已开始单曲播放「%s」，播完会自动停止，简短确认一句即可，随后对话会自动结束。", query),
			}}
		}
		return "control_music · 播放 " + query, gemini.ToolResult{Response: map[string]any{
			"ok":      true,
			"message": fmt.Sprintf("已开始为你播放「%s」，简短确认一句即可，随后对话会自动结束。", query),
		}}
	case "pause":
		if err := c.MusicPause(ctx); err != nil {
			return "control_music · 暂停失败", gemini.ToolResult{Response: map[string]any{"error": err.Error()}}
		}
		return "control_music · 暂停", gemini.ToolResult{Response: map[string]any{"ok": true, "message": "已暂停播放。"}}
	case "resume":
		if err := c.MusicResume(ctx); err != nil {
			return "control_music · 恢复失败", gemini.ToolResult{Response: map[string]any{"error": err.Error()}}
		}
		c.requestSessionEnd()
		return "control_music · 继续播放", gemini.ToolResult{Response: map[string]any{"ok": true, "message": "已继续播放，简短确认一句即可。"}}
	case "stop":
		if err := c.MusicStop(ctx); err != nil {
			return "control_music · 停止失败", gemini.ToolResult{Response: map[string]any{"error": err.Error()}}
		}
		return "control_music · 停止", gemini.ToolResult{Response: map[string]any{"ok": true, "message": "已停止播放音乐。"}}
	case "next":
		if err := c.MusicNext(ctx); err != nil {
			return "control_music · 切歌失败", gemini.ToolResult{Response: map[string]any{"error": err.Error()}}
		}
		c.requestSessionEnd()
		return "control_music · 下一首", gemini.ToolResult{Response: map[string]any{"ok": true, "message": "已切换到下一首，简短确认一句即可。"}}
	case "prev":
		if err := c.MusicPrev(ctx); err != nil {
			return "control_music · 切歌失败", gemini.ToolResult{Response: map[string]any{"error": err.Error()}}
		}
		c.requestSessionEnd()
		return "control_music · 上一首", gemini.ToolResult{Response: map[string]any{"ok": true, "message": "已切换到上一首，简短确认一句即可。"}}
	case "modes":
		modes, err := c.MusicModes(ctx)
		if err != nil {
			return "control_music · 查询模式失败", gemini.ToolResult{Response: map[string]any{"error": err.Error()}}
		}
		names := make([]string, 0, len(modes))
		for _, m := range modes {
			if strings.TrimSpace(m.Text) != "" {
				names = append(names, m.Text)
			}
		}
		return fmt.Sprintf("control_music · 听歌模式 (%d种)", len(names)), gemini.ToolResult{Response: map[string]any{
			"ok":      true,
			"modes":   names,
			"message": fmt.Sprintf("当前支持的听歌模式包括个性推荐以及：%s。请简短自然地介绍几种代表模式，询问用户想听哪种。", strings.Join(names, "、")),
		}}
	case "play_mode":
		modeName, _ := args["mode"].(string)
		modeName = strings.TrimSpace(modeName)
		matched, count, err := c.MusicPlayMode(ctx, modeName)
		if err != nil {
			log.Printf("tool control_music(play_mode %q) failed: %v", modeName, err)
			return "control_music · 切换模式失败", gemini.ToolResult{Response: map[string]any{
				"error": err.Error(),
			}}
		}
		c.requestSessionEnd()
		return "control_music · 模式 " + matched, gemini.ToolResult{Response: map[string]any{
			"ok":      true,
			"mode":    matched,
			"count":   count,
			"message": fmt.Sprintf("已为你开启「%s」听歌模式，简短确认一句即可，随后对话会自动结束。", matched),
		}}
	default:
		return "control_music · 未知动作", gemini.ToolResult{Response: map[string]any{
			"error": fmt.Sprintf("不支持的音乐控制动作 %q", action),
		}}
	}
}
