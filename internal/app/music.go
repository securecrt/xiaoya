package app

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"xiaoya-ai/internal/gemini"
	"xiaoya-ai/internal/music"
)

func (c *Controller) MusicClient() *music.Client {
	return c.musicClient
}

func (c *Controller) MusicPlayQuery(ctx context.Context, query string) error {
	if !c.musicClient.Configured() {
		return fmt.Errorf("未配置音乐服务地址")
	}
	if err := c.musicClient.PlayQuery(ctx, query); err != nil {
		return err
	}
	c.mu.Lock()
	c.musicPausedByConv = false
	c.mu.Unlock()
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
	if err := c.musicClient.PlayTracks(ctx, tracks, index); err != nil {
		return err
	}
	c.mu.Lock()
	c.musicPausedByConv = false
	c.mu.Unlock()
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

func (c *Controller) MusicResume(ctx context.Context) error {
	if !c.musicClient.Configured() {
		return fmt.Errorf("未配置音乐服务地址")
	}
	if err := c.musicClient.Resume(ctx); err != nil {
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
			query = "热门音乐"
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
	default:
		return "control_music · 未知动作", gemini.ToolResult{Response: map[string]any{
			"error": fmt.Sprintf("不支持的音乐控制动作 %q", action),
		}}
	}
}
