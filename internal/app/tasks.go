package app

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"xiaoya-ai/internal/audio"
	"xiaoya-ai/internal/gemini"
	"xiaoya-ai/internal/tasks"
)

const (
	defaultAlarmRingtone = "/usr/local/share/sounds/alarm-default.wav"
	taskMinVolumePct     = 75

	// Scheduled music fades in like a humane alarm clock: it
	// starts at scheduledMusicStartPct and ramps up over
	// scheduledMusicFadeDur to the listener's normal level,
	// clamped into [scheduledMusicMinPct, scheduledMusicMaxPct] —
	// never near-silent (pointless for waking up), never above
	// 70% no matter how loud last night left the speaker.
	scheduledMusicStartPct = 10
	scheduledMusicMinPct   = 30
	scheduledMusicMaxPct   = 70
	scheduledMusicFadeDur  = 60 * time.Second
	alarmFadeDur           = 30 * time.Second
	volumeFadeStep         = time.Second
)

// boostTaskVolume temporarily raises hardware volume to at least
// pct percent (a task's own configured volume, or taskMinVolumePct
// when the task doesn't set one) without persisting to config.json,
// so alarms and spoken reminders are clearly audible even when the
// speaker was previously turned down.
func (c *Controller) boostTaskVolume(pct int) {
	if pct <= 0 {
		pct = taskMinVolumePct
	}
	if pct > 100 {
		pct = 100
	}
	target := volumePctToRaw(pct)
	c.mu.Lock()
	c.volFadeGen++ // a task boost overrides any in-flight fade-in
	cur := c.volume
	if cur >= target {
		c.mu.Unlock()
		return
	}
	if c.taskRestoreVol < 0 {
		c.taskRestoreVol = cur
	}
	c.volume = target
	c.mu.Unlock()

	if _, err := audio.SetMasterVolume(target); err != nil {
		log.Printf("warn: task boost volume %d: %v", target, err)
	}
	log.Printf("task: temporarily raised volume %d%% -> %d%%", volumeRawToPct(cur), pct)
	c.broadcastStatus()
}

// restoreTaskVolume restores the volume saved by boostTaskVolume, if any.
func (c *Controller) restoreTaskVolume() {
	c.mu.Lock()
	orig := c.taskRestoreVol
	if orig < 0 {
		c.mu.Unlock()
		return
	}
	c.taskRestoreVol = -1
	c.volume = orig
	c.mu.Unlock()

	if _, err := audio.SetMasterVolume(orig); err != nil {
		log.Printf("warn: task restore volume %d: %v", orig, err)
	}
	log.Printf("task: restored volume -> %d%%", volumeRawToPct(orig))
	c.broadcastStatus()
}

// setVolumeRaw sets the hardware volume without persisting it and
// without disturbing task-restore state; the task volume machinery
// (boost, fade-in) manages levels itself.
func (c *Controller) setVolumeRaw(raw int) {
	raw = clampVolume(raw)
	if _, err := audio.SetMasterVolume(raw); err != nil {
		log.Printf("warn: amixer set Master %d: %v", raw, err)
	}
	c.mu.Lock()
	c.volume = raw
	c.mu.Unlock()
	c.broadcastStatus()
}

// fadeVolumeTo ramps the hardware volume up to targetPct over
// dur. It yields to everything: any other volume change (buttons,
// web, voice tool, task boost) bumps volFadeGen and the ramp
// stops at its next step, and it also stops when alive reports
// the sound it belongs to is over — a fade must never outlive
// its sound or fight the listener for the volume knob.
func (c *Controller) fadeVolumeTo(targetPct int, dur time.Duration, alive func() bool) {
	c.mu.Lock()
	c.volFadeGen++
	gen := c.volFadeGen
	startPct := volumeRawToPct(c.volume)
	c.mu.Unlock()
	if targetPct <= startPct {
		return
	}
	steps := int(dur / volumeFadeStep)
	if steps < 1 {
		steps = 1
	}
	for i := 1; i <= steps; i++ {
		time.Sleep(volumeFadeStep)
		c.mu.Lock()
		stale := c.volFadeGen != gen
		c.mu.Unlock()
		if stale || (alive != nil && !alive()) {
			return
		}
		c.setVolumeRaw(volumePctToRaw(startPct + (targetPct-startPct)*i/steps))
	}
	log.Printf("task: volume fade-in complete at %d%%", targetPct)
}

func (c *Controller) musicAlive() bool {
	return c.musicPlayer != nil && c.musicPlayer.IsActive()
}

// fadeFromPct resolves a task's ramp start percent (0 = default).
func fadeFromPct(v int) int {
	if v <= 0 {
		return scheduledMusicStartPct
	}
	if v > 100 {
		return 100
	}
	return v
}

// runScheduledMusic starts scheduled music the humane way. When
// the task carries its own sound profile, that rules: the music
// plays at the task's volume, ramping up to it from the task's
// start percent when fade-in is checked. Without a profile, the
// default applies: start quietly and ramp back up to the
// listener's normal level (clamped) over the next minute —
// wake-up music should build, not blast. If playback fails to
// start, the volume goes straight back to normal.
func (c *Controller) runScheduledMusic(ctx context.Context, text string, t tasks.Task) error {
	c.mu.Lock()
	normalPct := volumeRawToPct(c.volume)
	c.mu.Unlock()
	start := func() error {
		if err := c.MusicPlayScheduled(ctx, text); err != nil {
			c.setVolumeRaw(volumePctToRaw(normalPct))
			return err
		}
		return nil
	}
	if t.Volume > 0 {
		if t.FadeIn {
			c.setVolumeRaw(volumePctToRaw(fadeFromPct(t.FadeFrom)))
			if err := start(); err != nil {
				return err
			}
			go c.fadeVolumeTo(t.Volume, scheduledMusicFadeDur, c.musicAlive)
			return nil
		}
		c.setVolumeRaw(volumePctToRaw(t.Volume))
		return start()
	}
	targetPct := normalPct
	if targetPct < scheduledMusicMinPct {
		targetPct = scheduledMusicMinPct
	}
	if targetPct > scheduledMusicMaxPct {
		targetPct = scheduledMusicMaxPct
	}
	c.setVolumeRaw(volumePctToRaw(scheduledMusicStartPct))
	if err := start(); err != nil {
		return err
	}
	go c.fadeVolumeTo(targetPct, scheduledMusicFadeDur, c.musicAlive)
	return nil
}

func (c *Controller) TaskManager() *tasks.Manager {
	return c.taskMgr
}

// StopAlarm cancels an active local alarm ringtone if one is sounding.
// Returns true if an alarm was active and stopped.
func (c *Controller) StopAlarm() bool {
	c.mu.Lock()
	wasAlarming := c.alarming
	cancel := c.alarmCancel
	c.alarmGen++
	c.alarming = false
	c.alarmTitle = ""
	c.alarmCancel = nil
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if wasAlarming {
		c.restoreTaskVolume()
		c.syncLEDState()
		c.broadcastStatus()
	}
	return wasAlarming
}

func (c *Controller) executeScheduledTask(t tasks.Task) error {
	log.Printf("task triggered: id=%s action=%s title=%q payload=%q", t.ID, t.ActionType, t.Title, t.Payload)

	switch t.ActionType {
	case tasks.ActionRing:
		return c.runAlarmRing(t.Title, 60*time.Second, t)

	case tasks.ActionPlayMusic:
		query := strings.TrimSpace(t.Payload)
		if query == "" {
			query = t.Title
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return c.runScheduledMusic(ctx, query, t)

	case tasks.ActionStopMusic:
		// Silent sleep-timer stop: pause music without boosting volume or waking AI speech.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return c.MusicPause(ctx)

	case tasks.ActionSpeak:
		msg := strings.TrimSpace(t.Payload)
		if msg == "" {
			msg = t.Title
		}
		if ttsCfg := c.cfgMgr.Get().TTS; ttsCfg.Enabled && ttsCfg.UseForTasks {
			tctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			err := c.SpeakTTS(tctx, TTSOptions{
				Text:           msg,
				Volume:         t.Volume,
				InterruptSleep: true,
			})
			cancel()
			if err == nil {
				return nil
			}
			log.Printf("task local tts failed (%v), falling back to gemini speech", err)
		}
		prompt := fmt.Sprintf("定时提醒时间到了，请用自然温暖的简短口语播报以下提醒内容（不要追问、不要开启新话题）：%s", msg)
		if err := c.runOneShotTaskSpeech(prompt, t.Volume); err != nil {
			log.Printf("task speak failed (%v), falling back to local ringtone", err)
			return c.runAlarmRing(t.Title, 30*time.Second, t)
		}
		return nil

	case tasks.ActionAgent:
		raw := strings.TrimSpace(t.Payload)
		if raw == "" {
			raw = t.Title
		}
		return c.runAgentTask(raw, t.Volume)

	default:
		return c.runAlarmRing(t.Title, 30*time.Second, t)
	}
}

// waitForNoSession waits briefly for an active user conversation
// to end so a scheduled task does not barge into it.
func (c *Controller) waitForNoSession() {
	for i := 0; i < 15; i++ {
		c.mu.Lock()
		busy := c.session != nil
		c.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(2 * time.Second)
	}
}

func (c *Controller) runOneShotTaskSpeech(prompt string, volPct int) error {
	c.StopAlarm()
	c.waitForNoSession()
	c.boostTaskVolume(volPct)
	if err := c.SpeakText(prompt); err != nil {
		c.restoreTaskVolume()
		return err
	}
	c.requestTaskSessionEnd()
	return nil
}

// runAgentTask executes a scheduled agent instruction through the
// backend decider directly, then announces the outcome by voice.
// The instruction is already complete in writing; routing it
// through the Live voice model and hoping the model relays it
// proved unreliable — most task sessions sat silent until the
// failsafe closed them, and the instruction died without a trace.
// The decider must answer with a tool call, an answer, or an
// explicit no_action, so the outcome is always known here.
func (c *Controller) runAgentTask(instruction string, volPct int) error {
	c.StopAlarm()
	c.waitForNoSession()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	_, res := c.decideAndExecute(ctx, instruction, instruction)
	cancel()
	outcome, failed := agentOutcomeText(res)
	if failed {
		_ = c.runOneShotTaskSpeech(fmt.Sprintf("定时任务执行失败，请用简短口语向主人致歉并说明这个任务没能完成：%s", instruction), volPct)
		return fmt.Errorf("agent task failed: %s", outcome)
	}
	return c.runOneShotTaskSpeech(fmt.Sprintf("定时任务已执行完毕，请用自然温暖的简短口语向主人播报这个结果（不要追问、不要开启新话题）：%s", outcome), volPct)
}

// agentOutcomeText flattens a decision result into one speakable
// sentence and reports whether the decision ended in failure.
func agentOutcomeText(res gemini.ToolResult) (string, bool) {
	resp := res.Response
	if resp == nil {
		return "已执行。", false
	}
	if msg, _ := resp["error"].(string); msg != "" {
		return msg, true
	}
	if ans, _ := resp["answer"].(string); strings.TrimSpace(ans) != "" {
		return ans, false
	}
	if results, ok := resp["results"].([]map[string]any); ok {
		parts := make([]string, 0, len(results))
		failed := false
		for _, r := range results {
			if msg, _ := r["error"].(string); msg != "" {
				failed = true
				parts = append(parts, msg)
				continue
			}
			if inner, ok := r["result"].(map[string]any); ok {
				if msg, _ := inner["message"].(string); msg != "" {
					parts = append(parts, msg)
					continue
				}
				if msg, _ := inner["error"].(string); msg != "" {
					failed = true
					parts = append(parts, msg)
					continue
				}
			}
			parts = append(parts, "已执行一项操作。")
		}
		return strings.Join(parts, " "), failed
	}
	if msg, _ := resp["message"].(string); msg != "" {
		return msg, false
	}
	if msg, _ := resp["result"].(string); msg != "" {
		return msg, false
	}
	return "已执行。", false
}

func (c *Controller) runAlarmRing(title string, maxDur time.Duration, t tasks.Task) error {
	c.StopAlarm()
	fadeRing := t.FadeIn && t.Volume > 0
	if fadeRing {
		// Gentle alarm: start at the task's ramp floor (recording
		// the pre-alarm volume for the usual restore) and climb.
		c.mu.Lock()
		c.volFadeGen++
		if c.taskRestoreVol < 0 {
			c.taskRestoreVol = c.volume
		}
		c.mu.Unlock()
		c.setVolumeRaw(volumePctToRaw(fadeFromPct(t.FadeFrom)))
	} else {
		c.boostTaskVolume(t.Volume)
	}
	// Pause any playing music so the alarm is heard clearly.
	if c.pauseMusicPlayback() {
		c.mu.Lock()
		c.musicPausedByConv = false
		c.mu.Unlock()
	}

	ctx, cancel := context.WithTimeout(context.Background(), maxDur)
	c.mu.Lock()
	c.alarmGen++
	myGen := c.alarmGen
	c.alarming = true
	c.alarmTitle = title
	c.alarmCancel = cancel
	c.mu.Unlock()
	c.syncLEDState()
	c.broadcastStatus()
	if fadeRing {
		go c.fadeVolumeTo(t.Volume, alarmFadeDur, func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.alarming && c.alarmGen == myGen
		})
	}

	defer func() {
		cancel()
		c.mu.Lock()
		stillMine := c.alarmGen == myGen
		if stillMine {
			c.alarming = false
			c.alarmTitle = ""
			c.alarmCancel = nil
		}
		c.mu.Unlock()
		if stillMine {
			c.restoreTaskVolume()
			c.syncLEDState()
			c.broadcastStatus()
		}
	}()

	soundPath := strings.TrimSpace(c.cfgMgr.Get().Audio.AlarmSound)
	if soundPath == "" {
		soundPath = defaultAlarmRingtone
	}
	for ctx.Err() == nil {
		if err := audio.PlayFileContext(ctx, soundPath); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			// Fallback to synthesized chime if stock ringtone isn't available.
			c.playback.PlayChime(audio.ChimeStart)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(1500 * time.Millisecond):
			}
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(600 * time.Millisecond):
		}
	}
	return nil
}

// PreviewAlarmSound plays a single short preview (up to 6s) of the chosen
// ringtone file without entering full alarm loop state.
func (c *Controller) PreviewAlarmSound(path string) {
	p := strings.TrimSpace(path)
	if p == "" {
		p = strings.TrimSpace(c.cfgMgr.Get().Audio.AlarmSound)
	}
	if p == "" {
		p = defaultAlarmRingtone
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		if err := audio.PlayFileContext(ctx, p); err != nil && ctx.Err() == nil {
			log.Printf("warn: preview alarm sound %s: %v", p, err)
		}
	}()
}

func (c *Controller) toolManageTask(args map[string]any) (string, gemini.ToolResult) {
	action, _ := args["action"].(string)
	action = strings.ToLower(strings.TrimSpace(action))

	switch action {
	case "create":
		fadeIn, _ := args["fade_in"].(bool)
		in := tasks.CreateInput{
			Title:        strArg(args, "title"),
			ActionType:   strArg(args, "action_type"),
			Payload:      strArg(args, "payload"),
			DelaySeconds: argInt(args, "delay_seconds", 0),
			At:           strArg(args, "at"),
			Repeat:       normalizeTaskRepeatAlias(strArg(args, "repeat")),
			Volume:       argInt(args, "volume", 0),
			FadeIn:       fadeIn,
			FadeFrom:     argInt(args, "fade_from", 0),
		}
		t, err := c.taskMgr.Create(in)
		if err != nil {
			return "manage_task · 创建失败", gemini.ToolResult{Response: map[string]any{"error": err.Error()}}
		}
		when := t.FireAt.Local().Format("01-02 15:04")
		return fmt.Sprintf("manage_task · 创建 %s (%s)", t.Title, when), gemini.ToolResult{
			Response: map[string]any{
				"task":    t,
				"message": fmt.Sprintf("已设好「%s」，将在 %s 触发。", t.Title, when),
			},
		}

	case "list":
		list := c.taskMgr.List()
		if len(list) == 0 {
			return "manage_task · 暂无任务", gemini.ToolResult{Response: map[string]any{
				"tasks":   []any{},
				"message": "当前没有任何定时任务或闹钟。",
			}}
		}
		var b strings.Builder
		for _, t := range list {
			state := "启用"
			if !t.Enabled {
				state = "停用"
			}
			rep := ""
			if t.Repeat != "" {
				rep = "，重复:" + t.Repeat
			}
			fmt.Fprintf(&b, "- %s（%s，%s%s，%s）\n", t.Title, t.ActionType, t.FireAt.Local().Format("01-02 15:04"), rep, state)
		}
		return fmt.Sprintf("manage_task · 共 %d 项", len(list)), gemini.ToolResult{
			Response: map[string]any{
				"tasks":   list,
				"summary": strings.TrimSpace(b.String()),
			},
		}

	case "delete":
		target := strArg(args, "target")
		if target == "" {
			target = strArg(args, "title")
		}
		n, err := c.taskMgr.Delete(normalizeTaskDeleteTarget(target))
		if err != nil {
			return "manage_task · 删除失败", gemini.ToolResult{Response: map[string]any{"error": err.Error()}}
		}
		if n == 0 {
			return "manage_task · 未找到匹配任务", gemini.ToolResult{Response: map[string]any{
				"removed": 0,
				"message": "没有找到匹配的定时任务或闹钟。",
			}}
		}
		return fmt.Sprintf("manage_task · 删除 %d 项", n), gemini.ToolResult{
			Response: map[string]any{
				"removed": n,
				"message": fmt.Sprintf("已取消 %d 个定时任务。", n),
			},
		}

	case "dismiss":
		stopped := c.StopAlarm()
		if !stopped {
			return "manage_task · 无响铃", gemini.ToolResult{Response: map[string]any{"message": "当前没有正在响的闹钟。"}}
		}
		return "manage_task · 已关闭响铃", gemini.ToolResult{Response: map[string]any{"message": "已关闭闹钟。"}}

	case "snooze":
		c.mu.Lock()
		alarming := c.alarming
		title := c.alarmTitle
		c.mu.Unlock()
		if !alarming {
			return "manage_task · 无响铃", gemini.ToolResult{Response: map[string]any{"message": "当前没有正在响的闹钟，无法贪睡。"}}
		}
		if title == "" {
			title = "贪睡闹钟"
		}
		delay := argInt(args, "delay_seconds", 300)
		if delay < 30 {
			delay = 300
		}
		// Create the replacement alarm before silencing the
		// current one: if creation fails, the alarm keeps ringing
		// instead of being dismissed with nothing scheduled.
		t, err := c.taskMgr.Create(tasks.CreateInput{
			Title:        title,
			ActionType:   tasks.ActionRing,
			DelaySeconds: delay,
		})
		if err != nil {
			return "manage_task · 贪睡失败", gemini.ToolResult{Response: map[string]any{"error": err.Error()}}
		}
		c.StopAlarm()
		return fmt.Sprintf("manage_task · 贪睡 %d 分钟", delay/60), gemini.ToolResult{
			Response: map[string]any{
				"task":    t,
				"message": fmt.Sprintf("好的，已将闹钟延迟 %d 分钟后再响。", delay/60),
			},
		}

	default:
		return "manage_task · 未知动作", gemini.ToolResult{Response: map[string]any{
			"error": fmt.Sprintf("不支持的任务操作 %q", action),
		}}
	}
}

func strArg(args map[string]any, key string) string {
	v, _ := args[key].(string)
	return strings.TrimSpace(v)
}

func normalizeTaskDeleteTarget(q string) string {
	switch strings.TrimSpace(q) {
	case "全部", "所有":
		return "all"
	default:
		return q
	}
}

func normalizeTaskRepeatAlias(r string) string {
	switch strings.TrimSpace(r) {
	case "每天":
		return "daily"
	case "工作日":
		return "weekdays"
	case "周末":
		return "weekends"
	default:
		return r
	}
}
