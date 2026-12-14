# Xiaoya Mini: Bidirectional MCP Framework & Self-Hosted TTS Design

## 1. Goals & Architectural Principles

1. **Zero-bloat on speaker**: The A113X speaker has 215 MiB RAM and 113 MiB `/data`. Heavy TTS inference stays on the LAN PVE host (`10.0.0.20`, Intel i5-1135G7) via Docker (`kokoro-tts` on `:8880`), while `xiaoya-ai` stays a single static pure-Go binary with zero CGO dependencies.
2. **Bidirectional MCP**:
   - **MCP Server (`POST /mcp`)**: Exposes speaker capabilities (TTS speech, Gemini Q&A, music playback, volume/mute, scheduled tasks, night sleep/wake, live status) over standard MCP Streamable HTTP (JSON-RPC 2.0) with optional Bearer token auth.
   - **MCP Client (`internal/mcpclient`)**: Connects to external LAN/cloud MCP servers (Home Assistant, PVE, OpenClaw, etc.) and injects their tools into `Controller.actionTools()`, seamlessly consumed by the existing `delegate_to_agent -> internal/decider` pipeline without bloating Gemini Live's native-audio tool schema.
3. **Standard OpenAI TTS Protocol**: `internal/tts` speaks standard `POST /v1/audio/speech` (`response_format: "pcm"` 24kHz S16_LE mono streaming straight into `audio.Playback.WritePCM()`, with automatic WAV header parsing + linear resampling fallback).
4. **Strict Audio & Night-Sleep Arbitration**:
   - Never collide on ALSA `hw:0,2` (all audio flows through shared `c.playback.WritePCM()`).
   - Playing music is cleanly paused before TTS and resumed after playback drains.
   - Active Gemini voice sessions reject non-forced TTS calls cleanly instead of talking over the user.
   - Night low-power sleep (`nightSleeping`) is respected by default: TTS requests are declined during night sleep unless `interrupt_sleep: true` is explicitly passed; after an urgent announcement, the speaker stays in night sleep without waking the mic.

## 2. Package Layout

| Package / File | Responsibility |
| :--- | :--- |
| `internal/tts/client.go` | Streaming OpenAI `/v1/audio/speech` client (`pcm` 24kHz direct + `wav` parser/resampler), context timeout & cancel. |
| `internal/mcpproto/types.go` | Shared JSON-RPC 2.0 & MCP 2025-03-26 protocol structs (`Request`, `Response`, `Tool`, `Resource`, `CallToolResult`). |
| `internal/mcpserver/server.go` | Standard MCP Streamable HTTP handler (`POST /mcp`, optional Bearer auth, `initialize`, `ping`, `tools/list`, `tools/call`, `resources/list`, `resources/read`). |
| `internal/mcpclient/manager.go` | Multi-server external MCP client manager, `tools/list` caching, JSON Schema -> `gemini.Schema` conversion, `mcp_<server>_<tool>` namespacing, per-server allowlist & timeout isolation. |
| `internal/app/tts.go` | `Controller.SpeakTTS(ctx, opts)` audio arbitration (music pause/resume, temp volume, night-sleep guard, playback drain) + `tasks.ActionSpeak` local TTS integration. |
| `internal/app/mcp.go` | Registers Xiaoya MCP Server tools (9) & resources (3), wires `mcpclient` tools into `actionTools()`, and provides refresh/status helpers. |
| `internal/config/config.go` | Adds `TTSConfig` and `MCPConfig` persisted in `/etc/xiaoya/config.json`. |
| `internal/web/` | Mounts `/mcp`, `/api/tts`, `/api/mcp/status`, `/api/mcp/refresh` and adds TTS + MCP management UI in `index.html`. |

## 3. MCP Server Contract (`POST /mcp`)

### Tools
1. `speak_tts` — `text` (required), `voice`?, `speed`?, `volume`?, `interrupt_sleep`?
2. `ask_gemini` — `text` (required)
3. `music_play` — `query`?, `mode`?
4. `music_control` — `action`: `pause | resume | next | prev | stop`
5. `set_volume` — `volume`? (`0..100` percent or `120..220` raw), `muted`?
6. `task_create` — `action_type`, `title`, `payload`, `at`?, `delay_seconds`?, `repeat`?
7. `task_list` — list all scheduled tasks
8. `task_delete` — `id`
9. `device_control` — `action`: `wake | sleep | stop_alarm | led_demo | set_night_sleep`, `enabled`?

### Resources
- `xiaoya://status` — current state, volume, muted, music track, night sleep flag
- `xiaoya://system` — CPU %, SoC temp, RAM, Wi-Fi RSSI, uptime
- `xiaoya://tasks` — scheduled tasks JSON

### Simple REST Shortcut
- `POST /api/tts` — `{"text":"...", "voice":"...", "speed":1.0, "volume":180, "interrupt_sleep":false}`

## 4. Implementation Phases

- **Phase 1**: Deploy `kokoro-tts` Docker on PVE (`10.0.0.20:8880`), implement `internal/tts`, `Controller.SpeakTTS`, `POST /api/tts`, and local-TTS path for `tasks.ActionSpeak`.
- **Phase 2**: Implement `internal/mcpproto` and `internal/mcpserver` (`POST /mcp`) with all 9 tools and 3 resources + unit tests.
- **Phase 3**: Implement `internal/mcpclient` and inject external MCP tools into `Controller.actionTools()` + Web UI management for TTS & MCP.
- **Phase 4**: Full `go vet` / `go test`, silent live verification on `xiaoya` (respecting night sleep), commit/push, and repack `rootfs-xiaoya-latest.ubifs`.
