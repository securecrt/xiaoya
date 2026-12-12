# sodam-svc — 给小雅音箱用的无头汽水音乐服务

把 [SodaM](https://github.com/sodahub-org/sodam) 的无头核心 `sodam-core`
包成一个 HTTP 服务，跑在家里 NUC 的 Docker 里。小雅音箱（xiaoya-ai）
通过它点歌：登录、搜索、取流、解密、转码都在 NUC 上完成；音箱把
整首歌下载到内存里本地解码播放，播完扔掉，播放中预取下一首。

```
┌─────────────┐  HTTP 控制（登录/搜索/播放）   ┌──────────────────────┐
│  xiaoya-ai  │ ─────────────────────────────▶ │      sodam-svc       │
│  （音箱）    │ ◀───────────────────────────── │  (Docker @ NUC)      │
└─────────────┘  整曲 MP3 下载（内存播放）     │                      │
                                              │  sodam-core（vendored）│
                                              │    └─ libresoda ─────┼──▶ 汽水音乐服务
                                              │    └─ 签名服务 ───────┼──▶ libmssdk / 公共签名
                                              └──────────────────────┘
```

## 原理要点

- `sodam-core` 按上游设计就不依赖 GUI（配置、会话、队列、播放引擎
  都在里面），本服务直接把它当库用，GUI 层（GPUI）整个不要。
- **整曲下载、内存播放**：旧设计是服务端实时解码、推 1.5 Mbps
  PCM 流给音箱，音箱 Wi-Fi 一停顿（实测秒级）就卡顿。现在服务端
  只管队列与期望状态（`playback_seq` 指令序号），把缓存的 m4a
  用 ffmpeg 转成 48 kHz 立体声 128k MP3（缓存于
  `/data/cache/mp3/`）经 `/track.mp3` 整首下发；音箱下载到内存
  后本地解码播放、播完扔掉，播放中预取下一首，并回报位置与
  播完事件推进队列。下载再慢也只是起播等待，播放中不再受
  Wi-Fi 影响。运行时镜像因此带 ffmpeg。
- 取流是上游的「先下载解密到本地文件、再解码播放」模式，缓存落在
  `/data/cache`（Docker 卷），上限见 `config.json` 的
  `audio_cache_limit_mb`（默认 10 GiB，NUC 上无所谓，可调小）。
- **模式电台是无尽队列**（对齐官方客户端的 autoLoadMore）：模式启动
  时只取第一批（约 6 首），播放器保留推荐来源（RecommendationSource）
  与已播历史；当前曲目身后只剩 ≤2 首时（即第一批的第 4 首），后台
  用 `recommended_append` 带已播历史（当前曲目打头、倒序、封顶 30 条）
  抓下一批，去重后追加，并把新歌整批预下载进缓存——切过去是本地
  文件，无感衔接。队列见底而续批在途时状态停在 loading、落地自动
  接播；服务端确实没有新歌时才真正结束。搜索与普通队列无此行为，
  播完即停。离开模式（点播新队列 / 搜索 / 停止）会作废在途的续批。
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
curl "http://localhost:8377/track.mp3?id=<track_id>" -o track.mp3
```

## 本地构建（不用 Docker 时）

需要 Rust ≥ 1.89；运行时需要 ffmpeg（整曲转 MP3 用）：

```bash
sudo apt install ffmpeg   # Debian/Ubuntu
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
| `GET /modes` | 听歌模式列表 `{modes:[{text,...}]}`（熟悉 / 新鲜 / 专注 / 助眠等） |
| `POST /play_mode` | `{mode:"熟悉模式"}` 按模式开电台（空 mode 或「个性推荐」= 每日推荐），返回 `{ok, mode, count}`；队列会自动续批，见「原理要点」 |
| `GET /lyrics?id=` | 歌词行数组（id 可省略，默认当前曲目） |
| `POST /play` | `{tracks:[...], index:n}` 按给定队列播放，或 `{query:"..."}` 搜第一组结果播放 |
| `POST /play_index` | `{index:n}` 在当前队列内跳播（点队列行用这个，不要用 `/play` 重提整表——那会切断电台模式与续批状态） |
| `POST /pause` `/resume` `/toggle` `/stop` `/next` `/prev` | 播放控制（stop 清当前曲目、保留队列） |
| `POST /seek` | `{position_seconds: n}` 跳转到当前曲目内的指定位置 |
| `POST /volume` | `{value: 0.0~1.0}` 服务端音量（音箱端另有总音量） |
| `GET /status` | `{state, track, position_seconds, duration_seconds, volume, quality, preview, queue_index, queue_len, queue, mode_name, queue_gen, playback_seq, error}`（`queue` 为完整队列，`mode_name` 为当前电台模式名、非模式播放时为空；`queue_gen` 为当前队列的代号——每次新队列由 `/play`、`/play_mode` 响应发放并递增，音箱凭它确认"结束的是我这一队"，跨服务重启单调不回退） |
| `GET /track.mp3?id=` | 整首歌 MP3：48 kHz 立体声 128k，Content-Length 完整文件；未缓存时先下载解密再转码 |
| `POST /playback/finished` | `{queue_gen, track_id}` 音箱播完回报，服务推进队列 |
| `POST /playback/position` | `{queue_gen, track_id, position_seconds}` 音箱位置回报 |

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

## 与音箱端的衔接

已全部落地：xiaoya-ai 内置音乐客户端（调上面的 API + 整曲
MP3 下载到内存播放、预取下一首）、网页后台音乐页（扫码登录、封面/进度/同步
歌词、模式直选、队列点歌）、语音工具 `control_music`（点歌/暂停/
继续/切歌/停止/模式切换），以及对话与音乐之间的仲裁（唤醒时自动
暂停、对话结束恢复）。 turen 在音乐播放期间继续守麦克风（其 AEC
回采的是功放输出），所以播放中语音
暂停/停止不受影响。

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
