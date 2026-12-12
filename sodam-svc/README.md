# sodam-svc — 给小雅音箱用的无头汽水音乐服务

把 [SodaM](https://github.com/sodahub-org/sodam) 的无头核心 `sodam-core`
包成一个 HTTP 服务，跑在家里 NUC 的 Docker 里。小雅音箱（xiaoya-ai）
通过它点歌：登录、搜索、队列/电台续批、歌词、取流解密与缓存都在
NUC 上完成；音箱按曲目拉取缓存好的 m4a 文件、在本地解码播放，
暂停/seek/音量/播完推进都由音箱本地掌握并回报服务。

```
┌─────────────┐  HTTP 控制（登录/搜索/播放）   ┌──────────────────────┐
│  xiaoya-ai  │ ─────────────────────────────▶ │      sodam-svc       │
│  （音箱）    │ ◀───────────────────────────── │  (Docker @ NUC)      │
└─────────────┘  m4a 文件（Range 可续/可跳）   │                      │
                                              │  sodam-core（vendored）│
                                              │    └─ libresoda ─────┼──▶ 汽水音乐服务
                                              │    └─ 签名服务 ───────┼──▶ libmssdk / 公共签名
                                              └──────────────────────┘
```

## 原理要点

- `sodam-core` 按上游设计就不依赖 GUI（配置、会话、队列、播放引擎
  都在里面），本服务直接把它当库用，GUI 层（GPUI）整个不要。
  vendored 副本无本地代码补丁：上游播放引擎（rodio）照常编译，
  但本服务从不实例化它、不打开声卡——解码播放全在音箱本地。
  （因此构建仍需 ALSA 开发库供 cpal 链接探测，见「本地构建」。）
- 服务只管「哪首歌、文件在哪」：当前曲目在后台下载进缓存
  （`state=loading`），落盘后 `state=playing` 表示可拉取；音箱
  经 `GET /track.m4a?id=` 拉文件本地解码，播完调
  `POST /next {finished:true, queue_gen, track_id, position_seconds}`
  推进——代号或曲目对不上（过期握手）一律忽略，不会误切新队列。
  暂停/seek/音量是音箱本地的事，服务端无此 API；`/status` 的
  `position_seconds` 恒为 0、`volume` 恒为 1.0，仅为兼容保留。
- 取流是上游的「先下载解密到本地文件」模式，缓存落在
  `/data/cache`（Docker 卷），上限见 `config.json` 的
  `audio_cache_limit_mb`（默认 10 GiB，NUC 上无所谓，可调小）。
  同一首歌的并发下载（后台预取 vs 音箱拉文件）由 sodam-core
  内部的 per-file 下载锁串行化，后到者直接拿成品文件。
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
# 拉当前曲目文件（id 从 /status 的 track.id 取；支持 Range）
curl -o /tmp/track.m4a "http://localhost:8377/track.m4a?id=<track_id>"
```

## 本地构建（不用 Docker 时）

需要 Rust ≥ 1.89 与 ALSA 开发库（vendored sodam-core 的上游
rodio/cpal 播放引擎仍参与编译、cpal 链接探测用；服务运行时
从不实例化引擎、不打开声卡）：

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
| `GET /modes` | 听歌模式列表 `{modes:[{text,...}]}`（熟悉 / 新鲜 / 专注 / 助眠等） |
| `POST /play_mode` | `{mode:"熟悉模式"}` 按模式开电台（空 mode 或「个性推荐」= 每日推荐），返回 `{ok, mode, count, queue_gen}`；队列会自动续批，见「原理要点」 |
| `GET /lyrics?id=` | 歌词行数组（id 可省略，默认当前曲目） |
| `POST /play` | `{tracks:[...], index:n}` 按给定队列播放，或 `{query:"..."}` 搜第一组结果播放 |
| `POST /play_index` | `{index:n, position_seconds?}` 在当前队列内跳播（点队列行用这个，不要用 `/play` 重提整表——那会切断电台模式与续批状态），返回 `{ok, advanced, queue_gen, state, track, queue_index}` |
| `POST /next` `/prev` | 切歌，body 可选 `{queue_gen, track_id, position_seconds, finished}`；`finished:true` 为音箱自然播完的推进请求，仅当代号与当前曲目都对上才推进（过期握手返回 `advanced:false`），缺省为手动切歌无条件推进。返回同 `/play_index` |
| `POST /stop` | 停止：清模式、`state=stopped`，保留队列内容与 `queue_gen` 供音箱握手释放，返回 `{ok, queue_gen, state}` |
| `GET /status` | `{logged_in, state, track, position_seconds, duration_seconds, volume, quality, preview, queue_index, queue_len, queue, mode_name, queue_gen, error}`（`state` ∈ stopped/loading/playing，playing=当前曲已缓存可拉取，暂停由音箱本地掌握、不在此报告；`position_seconds` 恒 0、`volume` 恒 1.0；`queue` 为完整队列，`mode_name` 为当前电台模式名、非模式播放时为空；`queue_gen` 为当前队列的代号——每次新队列由 `/play`、`/play_mode` 响应发放并递增，音箱凭它确认"结束的是我这一队"，跨服务重启单调不回退） |
| `GET /track.m4a?id=` | 当前音质档位下该曲目的 m4a 文件（`audio/mp4`，支持单段 Range，206 + `Content-Range`）；缓存未命中且该曲在当前队列中时同步下载后发文件，不在队列且未缓存返回 404 |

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

xiaoya-ai 内置音乐客户端调上面的 API、拉 `/track.m4a` 在本地
解码播放（暂停/seek/音量/播完推进都在音箱侧），网页后台音乐页
（扫码登录、封面/进度/同步歌词、模式直选、队列点歌）、语音工具
`control_music`（点歌/暂停/继续/切歌/停止/模式切换），以及对话与
音乐之间的仲裁（唤醒时自动暂停、对话结束恢复）。

## 许可

AGPL-3.0-or-later（随上游 SodaM / libresoda）。

## 致谢

本服务站在以下开源项目的肩膀上，特此致谢：

- **[SodaM](https://github.com/sodahub-org/sodam)**（sodahub-org 及
  其维护者、贡献者）——汽水音乐第三方桌面客户端；本服务 vendored
  了它的领域层 `sodam-core`（会话、队列、音乐库封装），无本地补丁。
- **[libresoda](https://github.com/sodahub-org/libresoda)**——汽水
  音乐的接口、取流、解密与扫码登录实现，是整个服务的能力底座。
- **[libmssdk](https://github.com/sodahub-org/libmssdk)**——应用
  签名服务，让完整的音质链路得以工作；上游内置的公共签名服务
  也惠及了本服务的使用者。
- **[tiny_http](https://github.com/tiny-http/tiny-http)**、
  **[serde](https://github.com/serde-rs/serde)** 等 Rust 基础库——
  服务骨架所依赖的轮子。
- **汽水音乐**（字节跳动）——音乐内容与在线服务本身。

也感谢 SodaM 社区在扫码登录轮询节奏、签名链路等问题上留下的
实测笔记（散见于上游代码注释与文档），本服务的多处实现细节
直接受益于此。
