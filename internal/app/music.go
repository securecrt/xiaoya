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
// play action claimed on the service. Queue identity is a
// handshake: the finished-track advance and the stopped-release
// both key on this generation, never on timing.
func (c *Controller) noteMusicQueueStarted(gen uint64) {
	c.mu.Lock()
	c.musicPausedByConv = false
	if gen != 0 {
		c.musicQueueGen = gen
	}
	c.mu.Unlock()
}

// startMusicFromStatus waits until the service queue generation gen
// has a current track, then starts local playback of it. Play
// actions are asynchronous on the service (search/download run on
// worker threads), so this polls the reported state until the
// handshake condition holds instead of guessing a delay.
func (c *Controller) startMusicFromStatus(ctx context.Context, gen uint64) error {
	return c.startMusicFromStatusExcluding(ctx, gen, "")
}

func (c *Controller) startMusicFromStatusExcluding(ctx context.Context, gen uint64, excludeTrackID string) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		st, err := c.musicClient.Status(ctx)
		if err == nil && st.Track != nil && st.Track.ID != excludeTrackID && (gen == 0 || st.QueueGen == gen) && st.State != "stopped" {
			c.noteMusicQueueStarted(st.QueueGen)
			c.playLocalMusic(*st.Track, st.QueueGen)
			return nil
		}
		if err == nil && gen != 0 && st.QueueGen > gen {
			return fmt.Errorf("音乐队列已被新的播放请求取代")
		}
		if time.Now().After(deadline) {
			if err != nil {
				return err
			}
			return fmt.Errorf("音乐服务未返回可播放曲目")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// playLocalMusic starts local playback, deferring to an active
// conversation: the playback device is single-owner, so a track
// requested mid-session (voice "play music") starts paused with
// no sink open and resumes when the conversation ends, exactly
// like music that was already playing at wake time.
func (c *Controller) playLocalMusic(track music.Track, queueGen uint64) {
	c.mu.Lock()
	inSession := c.session != nil || c.state == StateConnecting ||
		c.state == StateListening || c.state == StateSpeaking
	if inSession {
		c.musicPausedByConv = true
	}
	c.mu.Unlock()
	c.musicPlayer.Play(c.musicClient.URL(), track, queueGen, 0, inSession)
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
	return c.startMusicFromStatus(ctx, gen)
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
	return c.startMusicFromStatus(ctx, gen)
}

// pauseMusicPlayback pauses local playback in place (pipeline
// frozen, position kept). Callers own musicPausedByConv because
// only the caller knows whether playback should auto-resume.
func (c *Controller) pauseMusicPlayback() bool {
	if c.musicPlayer == nil {
		return false
	}
	return c.musicPlayer.Pause()
}

func (c *Controller) MusicPause(ctx context.Context) error {
	c.mu.Lock()
	c.musicPausedByConv = false
	c.mu.Unlock()
	c.musicPlayer.Pause()
	return nil
}

// stoppedQueueIndex reports the queue entry to restart when the
// service queue is fully stopped: "play" re-starts the current
// queue entry locally.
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
	c.mu.Lock()
	inSession := c.session != nil || c.state == StateConnecting
	if inSession && c.musicPlayer.IsActive() {
		// Conversation is active: defer sink claim until StopConversation()
		// drains farewell TTS so we never collide on hw:0,2.
		c.musicPausedByConv = true
		c.mu.Unlock()
		return nil
	}
	c.musicPausedByConv = false
	c.mu.Unlock()
	if c.musicPlayer.IsActive() {
		c.musicPlayer.Resume()
		return nil
	}
	st, err := c.musicClient.Status(ctx)
	if err != nil {
		return err
	}
	if idx, stopped := stoppedQueueIndex(st); stopped {
		return c.MusicPlayIndex(ctx, idx)
	}
	if st.State == "stopped" || st.Track == nil {
		return fmt.Errorf("暂无播放队列")
	}
	c.noteMusicQueueStarted(st.QueueGen)
	c.playLocalMusic(*st.Track, st.QueueGen)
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

// playAdvanceResult starts local playback for the track an advance
// (next/prev/play_index) landed on. When the queue ran dry into a
// radio refill, the result reports loading with no new track yet:
// wait for the refill to land a track under the same generation.
func (c *Controller) playAdvanceResult(ctx context.Context, res music.AdvanceResult, prevTrackID string) error {
	c.mu.Lock()
	c.musicPausedByConv = false
	c.mu.Unlock()
	if res.State == "loading" && (res.Track == nil || res.Track.ID == prevTrackID) {
		// Radio refill in flight: the reported track is still the
		// one that just ended. Wait for a different track to land.
		return c.startMusicFromStatusExcluding(ctx, res.QueueGen, prevTrackID)
	}
	if res.Track != nil && res.State != "stopped" {
		c.noteMusicQueueStarted(res.QueueGen)
		c.playLocalMusic(*res.Track, res.QueueGen)
		return nil
	}
	if res.State == "loading" {
		return c.startMusicFromStatusExcluding(ctx, res.QueueGen, prevTrackID)
	}
	c.musicPlayer.Stop()
	return nil
}

func (c *Controller) MusicPlayIndex(ctx context.Context, index int) error {
	if !c.musicClient.Configured() {
		return fmt.Errorf("未配置音乐服务地址")
	}
	pos := c.musicPlayer.Snapshot().PositionSeconds
	res, err := c.musicClient.PlayIndex(ctx, index, pos)
	if err != nil {
		return err
	}
	return c.playAdvanceResult(ctx, res, "")
}

func (c *Controller) MusicNext(ctx context.Context) error {
	if !c.musicClient.Configured() {
		return fmt.Errorf("未配置音乐服务地址")
	}
	snap := c.musicPlayer.Snapshot()
	res, err := c.musicClient.Next(ctx, music.AdvanceRequest{
		QueueGen:        snap.QueueGen,
		TrackID:         snap.TrackID,
		PositionSeconds: snap.PositionSeconds,
	})
	if err != nil {
		return err
	}
	return c.playAdvanceResult(ctx, res, snap.TrackID)
}

func (c *Controller) MusicPrev(ctx context.Context) error {
	if !c.musicClient.Configured() {
		return fmt.Errorf("未配置音乐服务地址")
	}
	snap := c.musicPlayer.Snapshot()
	res, err := c.musicClient.Prev(ctx, music.AdvanceRequest{
		QueueGen:        snap.QueueGen,
		TrackID:         snap.TrackID,
		PositionSeconds: snap.PositionSeconds,
	})
	if err != nil {
		return err
	}
	return c.playAdvanceResult(ctx, res, snap.TrackID)
}

// MusicSeek moves local playback; the service queue is untouched.
func (c *Controller) MusicSeek(seconds float64) error {
	if !c.musicPlayer.Seek(seconds) {
		return fmt.Errorf("当前没有播放中的音乐")
	}
	return nil
}

// MusicStatusMerged is the web UI status: queue/track/mode from
// the service, state/position/duration overlaid from the local
// player (the only side that knows what is actually sounding).
func (c *Controller) MusicStatusMerged(ctx context.Context) (music.Status, error) {
	st, err := c.musicClient.Status(ctx)
	if err != nil {
		return st, err
	}
	snap := c.musicPlayer.Snapshot()
	if snap.Active && st.Track != nil && snap.TrackID == st.Track.ID {
		st.State = snap.State
		st.PositionSeconds = snap.PositionSeconds
		if snap.DurationSeconds > 0 {
			st.DurationSeconds = snap.DurationSeconds
		}
	}
	return st, nil
}

// onMusicTrackFinished advances the service queue when a track
// ends locally. The (queueGen, trackID) handshake makes stale
// finishes harmless: if the user already skipped, the service
// ignores the advance.
func (c *Controller) onMusicTrackFinished(trackID string, queueGen uint64, position float64, playErr error) {
	// Circuit breaker: a decode failure that repeats track after
	// track (bad decoder, unreachable file service) must stop,
	// not spin through the queue forever.
	c.mu.Lock()
	if playErr != nil && position < 5 {
		c.musicErrStreak++
	} else {
		c.musicErrStreak = 0
	}
	streak := c.musicErrStreak
	c.mu.Unlock()
	if streak >= 3 {
		log.Printf("music: %d consecutive track failures, stopping", streak)
		c.musicPlayer.Stop()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = c.musicClient.Stop(ctx)
		}()
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		res, err := c.musicClient.Next(ctx, music.AdvanceRequest{
			QueueGen:        queueGen,
			TrackID:         trackID,
			PositionSeconds: position,
			Finished:        true,
		})
		if err != nil {
			log.Printf("music: advance after finish failed: %v", err)
			return
		}
		if !res.Advanced && res.State != "loading" {
			// sodam-svc may have already auto-advanced past a failed track
			// to the next cached track under the same queue generation.
			if res.QueueGen == queueGen && res.Track != nil && res.Track.ID != trackID && res.State != "stopped" {
				if err := c.playAdvanceResult(ctx, res, trackID); err != nil {
					log.Printf("music: start auto-advanced track failed: %v", err)
				}
			}
			return // stale finish or queue exhausted
		}
		if err := c.playAdvanceResult(ctx, res, trackID); err != nil {
			log.Printf("music: start next track failed: %v", err)
		}
	}()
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
	if err := c.startMusicFromStatus(ctx, gen); err != nil {
		return matched, count, err
	}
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
