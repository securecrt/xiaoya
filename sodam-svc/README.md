# sodam-svc — 给小雅音箱用的无头汽水音乐服务

把 [SodaM](https://github.com/sodahub-org/sodam) 的无头核心 `sodam-core`
包成一个 HTTP 服务，跑在家里 NUC 的 Docker 里。小雅音箱（xiaoya-ai）
通过它点歌：登录、搜索、取流、解密、解码都在 NUC 上完成，音箱只
接收一条 PCM 音频流来播放，自身不背音乐的重活。

```
┌─────────────┐  HTTP 控制（登录/搜索/播放）   ┌──────────────────────┐
│  xiaoya-ai  │ ─────────────────────────────▶ │      sodam-svc       │
│  （音箱）    │ ◀───────────────────────────── │  (Docker @ NUC)      │
└─────────────┘  PCM 流 48kHz/立体声/L16      │                      │
                                              │  sodam-core（vendored）│
                                              │    └─ libresoda ─────┼──▶ 汽水音乐服务
                                              │    └─ 签名服务 ───────┼──▶ libmssdk / 公共签名
                                              └──────────────────────┘
```

## 原理要点

- `sodam-core` 按上游设计就不依赖 GUI（配置、会话、队列、播放引擎
  都在里面），本服务直接把它当库用，GUI 层（GPUI）整个不要。
- 上游播放引擎（rodio）本来把混音结果送进本机声卡。本服务给
  vendored 的 `sodam-core` 打了一个小补丁
  （`PlaybackEngine::with_shared_mixer`，见 `vendor/sodam-core/src/audio.rs`）：
  引擎的输出落在一个由服务持有的混音器上，服务另起一个线程按实时
  速率拉取混音结果（**拉取速率就是播放时钟**，拉快了歌会加速播完），
  转成 L16 后经 `/stream.pcm` 推给音箱。没有曲目在播时混音器不产
  样本，引出端自动补静音，保证音频流连续不断。
- 取流是上游的「先下载解密到本地文件、再解码播放」模式，缓存落在
  `/data/cache`（Docker 卷），上限见 `config.json` 的
  `audio_cache_limit_mb`（默认 10 GiB，NUC 上无所谓，可调小）。
- 扫码登录是纯 HTTP 流程：服务生成二维码 → 手机上的汽水音乐 App
  扫码确认 → 服务自己按 6 秒间隔轮询（上游实测：3 秒轮询会触发
  限流 `error_code=7`、丢确认握手）→ Cookie 落盘到
  `/data/config.json`，重启不丢。

## 快速开始（NUC 上）

```bash
cd sodam-svc
docker compose up -d --build
curl http://localhost:8377/health        # {"ok":true,"logged_in":false}
```

首次登录（之后由 xiaoya-ai 的网页后台代办，手动流程如下）：

```bash
# 1) 取二维码（返回 JSON，qr_image 是 data URL 图片，浏览器打开即可扫）
curl -X POST http://localhost:8377/login/qr
# 2) 用汽水音乐 App 扫码并在手机上确认
# 3) 查登录进度，phase 变为 success 即完成
curl http://localhost:8377/login/status
```

播放自测：

```bash
curl "http://localhost:8377/search?q=周杰伦"
curl -X POST http://localhost:8377/play -d '{"query":"周杰伦"}'
curl http://localhost:8377/status
curl http://localhost:8377/stream.pcm | ffplay -f s16le -ar 48000 -ac 2 -
```

## 本地构建（不用 Docker 时）

需要 Rust ≥ 1.89 与 ALSA 开发库（rodio/cpal 链接用；运行时并不
真的打开声卡）：

```bash
sudo apt install libasound2-dev pkg-config   # Debian/Ubuntu
cargo build --release
SODAM_CONFIG_PATH=./data/config.json SODAM_CACHE_DIR=./data/cache ./target/release/sodam-svc
```

## API

| 方法与路径 | 说明 |
| --- | --- |
| `GET /health` | 存活与登录状态 |
| `POST /login/qr` | 开始扫码登录，返回 `{qr_image, scan_url, expire_time}` |
| `GET /login/status` | 登录进度 `{phase, message, need_second_verify, logged_in}`，phase ∈ none/waiting/scanned/success/expired/failed |
| `GET /search?q=` | 搜索歌曲，返回 `{tracks:[{id,title,artist,album,cover,duration_seconds,vip}]}` |
| `POST /play` | `{tracks:[...], index:n}` 按给定队列播放，或 `{query:"..."}` 搜第一组结果播放 |
| `POST /pause` `/resume` `/toggle` `/stop` `/next` `/prev` | 播放控制（stop 清当前曲目、保留队列） |
| `POST /volume` | `{value: 0.0~1.0}` 服务端音量（音箱端另有总音量） |
| `GET /status` | `{state, track, position_seconds, duration_seconds, volume, quality, preview, queue_index, queue_len, error}` |
| `GET /stream.pcm` | 实时 PCM 流：48 kHz、立体声、L16 小端，HTTP chunked；暂停/空闲时为静音 |

服务无鉴权，**只应部署在可信局域网内**，不要把端口暴露到公网。

## 配置（环境变量）

| 变量 | 说明 |
| --- | --- |
| `SODAM_SVC_PORT` | 监听端口，默认 `8377` |
| `SODAM_CONFIG_PATH` | 配置文件路径（登录 Cookie、设备身份、设置都存这里），Docker 内为 `/data/config.json` |
| `SODAM_CACHE_DIR` | 音频缓存根目录，Docker 内为 `/data/cache` |
| `SODAM_QUALITY` | 音质意图：`auto` / `best` / `hires` / `lossless` / `dolby` / `highest` / `medium` / `low`，从下一首起生效 |
| `QISHUI_SIGNER_URL` / `QISHUI_SIGNER_TOKEN` | 自建签名服务地址/令牌；不设则用 sodam-core 内置的公共签名服务 |

## 已知事项

- **签名是完整音质的门票**：汽水接口的请求签名（`x-helios` /
  `x-medusa`）只能由 libmssdk 签名服务出具。默认使用上游内置的
  公共签名服务，开箱可用；哪天它不可用了，VIP 曲目会**静默降级
  成 30 秒试听**（`/status` 的 `preview` 字段为 true）。想摆脱
  依赖可以自建 libmssdk 后用 `QISHUI_SIGNER_URL` 指过来。
- **二次验证未闭环**：极少数账号扫码后会被要求二次验证
  （`need_second_verify`），该流程上游靠本地浏览器完成，无头模式
  暂未打通；真碰上先在自己的电脑上用官方客户端登录同一账号
  完成验证再重试。
- **设备身份要稳定**：`config.json` 里的 `device_id` / `iid` /
  `fp` 与登录态绑定，备份 `data/` 卷即可迁移，不要随意删。
- 本项目为非官方第三方改造，与汽水音乐官方无关；账号与曲库
  均来自官方服务，请遵守其服务条款。

## 与音箱端的衔接（第二阶段）

xiaoya-ai 将增加：音乐客户端（调上面的 API + 拉 `/stream.pcm`
播放）、网页后台的音乐页（登录二维码、正在播放）、Gemini 音乐
工具（点歌/暂停/停止/下一首），以及对话与音乐之间的仲裁
（唤醒时自动暂停、对话结束恢复）。 turen 在音乐播放期间继续
守麦克风（其 AEC 回采的是功放输出，与音源在 NUC 解码不冲突），
所以播放中语音暂停/停止不受影响。

## 许可

AGPL-3.0-or-later（随上游 SodaM / libresoda）。

## 致谢

本服务站在以下开源项目的肩膀上，特此致谢：

- **[SodaM](https://github.com/sodahub-org/sodam)**（sodahub-org 及
  其维护者、贡献者）——汽水音乐第三方桌面客户端；本服务 vendored
  了它的领域层 `sodam-core`（会话、队列、播放引擎、音乐库封装），
  并在其上做了一处引出 PCM 的小补丁。
- **[libresoda](https://github.com/sodahub-org/libresoda)**——汽水
  音乐的接口、取流、解密与扫码登录实现，是整个服务的能力底座。
- **[libmssdk](https://github.com/sodahub-org/libmssdk)**——应用
  签名服务，让完整的音质链路得以工作；上游内置的公共签名服务
  也惠及了本服务的使用者。
- **[rodio](https://github.com/RustAudio/rodio) /
  [cpal](https://github.com/RustAudio/cpal)**（RustAudio 社区）——
  纯 Rust 的播放引擎与混音器，本服务的 PCM 引出正是建在它的
  混音器抽象之上。
- **[tiny_http](https://github.com/tiny-http/tiny-http)**、
  **[serde](https://github.com/serde-rs/serde)** 等 Rust 基础库——
  服务骨架所依赖的轮子。
- **汽水音乐**（字节跳动）——音乐内容与在线服务本身。

也感谢 SodaM 社区在扫码登录轮询节奏、签名链路等问题上留下的
实测笔记（散见于上游代码注释与文档），本服务的多处实现细节
直接受益于此。
