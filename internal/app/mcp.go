package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"xiaoya-ai/internal/config"
	"xiaoya-ai/internal/gemini"
	"xiaoya-ai/internal/mcpclient"
	"xiaoya-ai/internal/mcpproto"
	"xiaoya-ai/internal/mcpserver"
	"xiaoya-ai/internal/tasks"
)

// MCPHandler returns the standard MCP Streamable HTTP handler (POST /mcp).
func (c *Controller) MCPHandler() http.Handler {
	return c.mcpServer
}

// MCPClientStatuses returns connection and tool-count telemetry for all
// configured external MCP servers.
func (c *Controller) MCPClientStatuses() []mcpclient.ServerStatus {
	if c.mcpClients == nil {
		return []mcpclient.ServerStatus{}
	}
	return c.mcpClients.Statuses()
}

// TestMCPClient probes a single external MCP server config without modifying
// the saved client list.
func (c *Controller) TestMCPClient(ctx context.Context, cfg config.MCPClientConfig) mcpclient.ServerStatus {
	if c.mcpClients == nil {
		return mcpclient.ServerStatus{Name: cfg.Name, URL: cfg.URL, LastError: "mcp client manager unavailable"}
	}
	return c.mcpClients.TestOne(ctx, cfg)
}

// RefreshMCPClients re-discovers tools from all enabled external MCP servers.
func (c *Controller) RefreshMCPClients(ctx context.Context) []mcpclient.ServerStatus {
	if c.mcpClients == nil {
		return []mcpclient.ServerStatus{}
	}
	c.mcpClients.Configure(c.cfgMgr.Get().MCP.Clients)
	return c.mcpClients.RefreshAll(ctx)
}

// WakeFromNightSleep exits night low-power sleep immediately and starts a
// fresh 15-minute idle hold window.
func (c *Controller) WakeFromNightSleep() {
	now := time.Now()
	c.mu.Lock()
	c.nightWakeUntil = now.Add(nightWakeHold)
	wasSleeping := c.nightSleeping
	c.nightSleeping = false
	c.mu.Unlock()
	if wasSleeping {
		c.syncLEDState()
		c.syncWakeMode()
		c.broadcastStatus()
	}
}

// EnterNightSleepNow places the speaker into low-power sleep immediately when
// idle (expires once any button is pressed or daytime resumes).
func (c *Controller) EnterNightSleepNow() error {
	c.mu.Lock()
	if c.session != nil || c.state != StateIdle || c.alarming {
		c.mu.Unlock()
		return fmt.Errorf("speaker is busy (state=%s)", c.state)
	}
	c.nightWakeUntil = time.Time{}
	c.nightSleeping = true
	c.mu.Unlock()
	c.syncLEDState()
	c.syncWakeMode()
	c.broadcastStatus()
	return nil
}

func (c *Controller) initMCPServer() *mcpserver.Server {
	srv := mcpserver.New(mcpserver.Options{
		Name:    "xiaoya-mini",
		Version: "1.0.0",
		Enabled: func() bool { return c.cfgMgr.Get().MCP.ServerEnabled },
		Token:   func() string { return c.cfgMgr.Get().MCP.ServerToken },
	})

	// 1. speak_tts — verbatim speech via self-hosted OpenAI-compatible TTS.
	srv.RegisterTool(mcpproto.Tool{
		Name:        "speak_tts",
		Description: "通过自托管 TTS（如 PVE Kokoro-82M）让晓雅音箱逐字朗读指定文字；播歌中自动暂停并在念完后恢复。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text":            map[string]any{"type": "string", "description": "要朗读的文字内容"},
				"voice":           map[string]any{"type": "string", "description": "可选音色（如 zf_xiaoxiao / zm_yunxi）"},
				"speed":           map[string]any{"type": "number", "description": "可选语速（0.25..4.0，默认 1.0）"},
				"volume":          map[string]any{"type": "integer", "description": "可选临时音量（1..100 百分比或 120..220 原始值）"},
				"interrupt_sleep": map[string]any{"type": "boolean", "description": "夜间休眠中是否允许强行播报（默认 false）"},
			},
			"required": []string{"text"},
		},
	}, func(ctx context.Context, args map[string]any) (string, error) {
		text, _ := args["text"].(string)
		voice, _ := args["voice"].(string)
		speed := jsonFloat(args["speed"])
		vol := jsonInt(args["volume"])
		interrupt, _ := args["interrupt_sleep"].(bool)
		if err := c.SpeakTTS(ctx, TTSOptions{
			Text:           text,
			Voice:          voice,
			Speed:          speed,
			Volume:         vol,
			InterruptSleep: interrupt,
		}); err != nil {
			return "", err
		}
		return fmt.Sprintf("已朗读：%s", strings.TrimSpace(text)), nil
	})

	// 2. ask_gemini — send text into Gemini Live voice Q&A.
	srv.RegisterTool(mcpproto.Tool{
		Name:        "ask_gemini",
		Description: "向晓雅的 Gemini Live 发送一段文字，让 AI 回答并用语音播报。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text": map[string]any{"type": "string", "description": "要发给 Gemini 的问题或指令"},
			},
			"required": []string{"text"},
		},
	}, func(ctx context.Context, args map[string]any) (string, error) {
		text, _ := args["text"].(string)
		if err := c.SpeakText(text); err != nil {
			return "", err
		}
		return "已发送给 Gemini 语音回答", nil
	})

	// 3. music_play — play by search query or listening mode.
	srv.RegisterTool(mcpproto.Tool{
		Name:        "music_play",
		Description: "在晓雅音箱上搜索播放歌曲，或按听歌模式名（如「起床」「轻音乐」）开始播歌。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "歌名、歌手或关键词"},
				"mode":  map[string]any{"type": "string", "description": "听歌模式名（优先于 query）"},
			},
		},
	}, func(ctx context.Context, args map[string]any) (string, error) {
		mode, _ := args["mode"].(string)
		query, _ := args["query"].(string)
		if strings.TrimSpace(mode) != "" {
			name, n, err := c.MusicPlayMode(ctx, mode)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("已开始播放模式「%s」（%d 首）", name, n), nil
		}
		if strings.TrimSpace(query) == "" {
			return "", fmt.Errorf("query or mode is required")
		}
		if err := c.MusicPlayQuery(ctx, query); err != nil {
			return "", err
		}
		return fmt.Sprintf("已开始播放：%s", strings.TrimSpace(query)), nil
	})

	// 4. music_control — pause/resume/next/prev/stop.
	srv.RegisterTool(mcpproto.Tool{
		Name:        "music_control",
		Description: "控制晓雅音箱当前的音乐播放状态。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"pause", "resume", "next", "prev", "stop"},
					"description": "控制动作",
				},
			},
			"required": []string{"action"},
		},
	}, func(ctx context.Context, args map[string]any) (string, error) {
		act, _ := args["action"].(string)
		var err error
		switch strings.ToLower(strings.TrimSpace(act)) {
		case "pause":
			err = c.MusicPause(ctx)
		case "resume":
			err = c.MusicResume(ctx)
		case "next":
			err = c.MusicNext(ctx)
		case "prev":
			err = c.MusicPrev(ctx)
		case "stop":
			err = c.MusicStop(ctx)
		default:
			return "", fmt.Errorf("unknown music action %q", act)
		}
		if err != nil {
			return "", err
		}
		return "音乐控制成功：" + act, nil
	})

	// 5. set_volume — adjust speaker volume and/or mute.
	srv.RegisterTool(mcpproto.Tool{
		Name:        "set_volume",
		Description: "调节晓雅音箱音量（支持 1..100 百分比或 120..220 原始值）或切换静音。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"volume": map[string]any{"type": "integer", "description": "音量值（1..100 百分比或 120..220 原始值）"},
				"muted":  map[string]any{"type": "boolean", "description": "是否静音麦克风"},
			},
		},
	}, func(ctx context.Context, args map[string]any) (string, error) {
		var msgs []string
		if rawVol, ok := normalizeVolumeArg(jsonInt(args["volume"])); ok {
			v, err := c.SetVolume(rawVol, true)
			if err != nil {
				return "", err
			}
			msgs = append(msgs, fmt.Sprintf("音量已设为 %d", v))
		}
		if muted, ok := args["muted"].(bool); ok {
			c.SetMute(muted)
			if muted {
				msgs = append(msgs, "已静音")
			} else {
				msgs = append(msgs, "已取消静音")
			}
		}
		if len(msgs) == 0 {
			return "", fmt.Errorf("volume or muted is required")
		}
		return strings.Join(msgs, "，"), nil
	})

	// 6. task_create — create alarm / reminder / scheduled music.
	srv.RegisterTool(mcpproto.Tool{
		Name:        "task_create",
		Description: "在晓雅音箱上创建定时任务（闹钟 ring、语音提醒 speak、定时放歌 play_music、定时停歌 stop_music）。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action_type":   map[string]any{"type": "string", "enum": []string{"ring", "speak", "play_music", "stop_music", "agent"}},
				"title":         map[string]any{"type": "string", "description": "任务标题"},
				"payload":       map[string]any{"type": "string", "description": "提醒内容 / 歌名 / 模式名"},
				"at":            map[string]any{"type": "string", "description": "触发时间（YYYY-MM-DD HH:MM 或 HH:MM）"},
				"delay_seconds": map[string]any{"type": "integer", "description": "相对延迟秒数（与 at 二选一）"},
				"repeat":        map[string]any{"type": "string", "description": "可选重复规则（daily / weekdays / weekends / mon,wed）"},
				"volume":        map[string]any{"type": "integer", "description": "可选播报音量"},
			},
			"required": []string{"action_type", "title"},
		},
	}, func(ctx context.Context, args map[string]any) (string, error) {
		if c.taskMgr == nil {
			return "", fmt.Errorf("task manager unavailable")
		}
		actStr, _ := args["action_type"].(string)
		title, _ := args["title"].(string)
		payload, _ := args["payload"].(string)
		atStr, _ := args["at"].(string)
		repeatStr, _ := args["repeat"].(string)
		delaySec := jsonInt(args["delay_seconds"])
		vol := jsonInt(args["volume"])

		t, err := c.taskMgr.Create(tasks.CreateInput{
			Title:        strings.TrimSpace(title),
			ActionType:   strings.TrimSpace(actStr),
			Payload:      strings.TrimSpace(payload),
			DelaySeconds: delaySec,
			At:           strings.TrimSpace(atStr),
			Repeat:       strings.TrimSpace(repeatStr),
			Volume:       vol,
		})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("已创建任务 %s（%s，下次触发 %s）", t.ID, t.Title, t.FireAt.Format("2006-01-02 15:04:05")), nil
	})

	// 7. task_list — list scheduled tasks.
	srv.RegisterTool(mcpproto.Tool{
		Name:        "task_list",
		Description: "列出晓雅音箱当前所有定时任务和闹钟。",
	}, func(ctx context.Context, args map[string]any) (string, error) {
		if c.taskMgr == nil {
			return "[]", nil
		}
		b, err := json.MarshalIndent(c.taskMgr.List(), "", "  ")
		if err != nil {
			return "", err
		}
		return string(b), nil
	})

	// 8. task_delete — delete a task by ID.
	srv.RegisterTool(mcpproto.Tool{
		Name:        "task_delete",
		Description: "按 ID 删除晓雅音箱上的指定定时任务或闹钟。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": map[string]any{"type": "string", "description": "任务 ID"},
			},
			"required": []string{"id"},
		},
	}, func(ctx context.Context, args map[string]any) (string, error) {
		if c.taskMgr == nil {
			return "", fmt.Errorf("task manager unavailable")
		}
		id, _ := args["id"].(string)
		n, err := c.taskMgr.Delete(strings.TrimSpace(id))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("已删除 %d 个任务（%s）", n, strings.TrimSpace(id)), nil
	})

	// 9. device_control — wake/sleep/stop_alarm/led_demo/set_night_sleep.
	srv.RegisterTool(mcpproto.Tool{
		Name:        "device_control",
		Description: "控制晓雅音箱硬件状态：唤醒(wake)、立即休眠(sleep)、停闹钟(stop_alarm)、灯光演示(led_demo)、开关夜间休眠(set_night_sleep)。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":  map[string]any{"type": "string", "enum": []string{"wake", "sleep", "stop_alarm", "led_demo", "set_night_sleep"}},
				"enabled": map[string]any{"type": "boolean", "description": "当 action=set_night_sleep 时指定开关状态"},
			},
			"required": []string{"action"},
		},
	}, func(ctx context.Context, args map[string]any) (string, error) {
		act, _ := args["action"].(string)
		switch strings.ToLower(strings.TrimSpace(act)) {
		case "wake":
			c.WakeFromNightSleep()
			return "已从夜间休眠唤醒（15 分钟空闲保持）", nil
		case "sleep":
			if err := c.EnterNightSleepNow(); err != nil {
				return "", err
			}
			return "已进入低功耗休眠模式", nil
		case "stop_alarm":
			if c.StopAlarm() {
				return "已停止响铃", nil
			}
			return "当前没有响铃中的闹钟", nil
		case "led_demo":
			c.TriggerLEDDemo()
			return "已触发灯光演示", nil
		case "set_night_sleep":
			en, ok := args["enabled"].(bool)
			if !ok {
				return "", fmt.Errorf("enabled boolean is required for set_night_sleep")
			}
			oldCfg := c.cfgMgr.Get()
			newCfg, err := c.cfgMgr.Update(func(cfg *config.Config) {
				cfg.LED.NightSleepEnabled = en
			})
			if err != nil {
				return "", err
			}
			c.ApplyConfig(oldCfg, newCfg)
			c.syncWakeMode()
			c.broadcastStatus()
			return fmt.Sprintf("夜间低功耗休眠已设为 %v", en), nil
		default:
			return "", fmt.Errorf("unknown device action %q", act)
		}
	})

	// Resources: xiaoya://status, xiaoya://system, xiaoya://tasks
	srv.RegisterResource(mcpproto.Resource{
		URI:         "xiaoya://status",
		Name:        "Speaker Status",
		Description: "晓雅音箱当前运行状态、音量、静音、夜间休眠与音乐播放状态",
		MimeType:    "application/json",
	}, func(ctx context.Context) (string, string, error) {
		snap := c.Snapshot()
		payload := map[string]any{
			"state":            snap.State,
			"night_sleeping":   snap.NightSleeping,
			"volume":           snap.Volume,
			"muted":            snap.Muted,
			"bluetooth_active": snap.BluetoothActive,
			"gemini_connected": snap.GeminiConnected,
			"alarming":         snap.Alarming,
			"music_playing":    c.musicPlayer != nil && c.musicPlayer.IsPlaying(),
		}
		b, err := json.MarshalIndent(payload, "", "  ")
		return "application/json", string(b), err
	})

	srv.RegisterResource(mcpproto.Resource{
		URI:         "xiaoya://system",
		Name:        "System Telemetry",
		Description: "晓雅音箱 CPU、SoC 温度、内存、存储、Wi-Fi 与运行时间",
		MimeType:    "application/json",
	}, func(ctx context.Context) (string, string, error) {
		snap := c.Snapshot()
		b, err := json.MarshalIndent(snap.System, "", "  ")
		return "application/json", string(b), err
	})

	srv.RegisterResource(mcpproto.Resource{
		URI:         "xiaoya://tasks",
		Name:        "Scheduled Tasks",
		Description: "晓雅音箱定时任务与闹钟列表",
		MimeType:    "application/json",
	}, func(ctx context.Context) (string, string, error) {
		var list any = []any{}
		if c.taskMgr != nil {
			list = c.taskMgr.List()
		}
		b, err := json.MarshalIndent(list, "", "  ")
		return "application/json", string(b), err
	})

	return srv
}

// mcpClientActionTools converts discovered external MCP client tools into
// Controller toolDefs so the backend decider can invoke them during voice chat.
func (c *Controller) mcpClientActionTools() []toolDef {
	if c.mcpClients == nil {
		return nil
	}
	bound := c.mcpClients.BoundTools()
	if len(bound) == 0 {
		return nil
	}
	out := make([]toolDef, 0, len(bound))
	for _, bt := range bound {
		bt := bt
		out = append(out, toolDef{
			decl: bt.Decl,
			run: func(args map[string]any) (string, gemini.ToolResult) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				resText, err := c.mcpClients.CallTool(ctx, bt.ServerName, bt.RemoteName, args)
				if err != nil {
					return fmt.Sprintf("MCP[%s.%s] 失败: %v", bt.ServerName, bt.RemoteName, err), gemini.ToolResult{
						Response: map[string]any{"ok": false, "error": err.Error()},
					}
				}
				disp := fmt.Sprintf("MCP[%s.%s]", bt.ServerName, bt.RemoteName)
				return disp, gemini.ToolResult{
					Response: map[string]any{"ok": true, "result": resText},
				}
			},
		})
	}
	return out
}

func jsonInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return 0
	}
}

func jsonFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	default:
		return 0
	}
}
