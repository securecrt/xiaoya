# 晓雅 Mini (`AI-002`) — Gemini Live AI 智能音箱改造

主线系统（内核/rootfs/唤醒/AEC）构建总手册：~/workspace/xiaoya-kernel/BUILD.md；xiaoya-ai 构建部署见其 §8。
将闲置/断服的 **喜马拉雅 晓雅 Mini（型号 `AI-002`）** 改造为一台完全自主可控的 **Gemini Live 实时语音 AI 音箱**：**免刷机、零变砖风险**，保留原厂硬件音频链路与外壳音腔，替换原厂 Rokid 封闭服务，通过网页后台自由配置人设、音色、灯效与蓝牙模式。

---

## 1. 已验证的硬件与系统规格

| 模块 | 规格 / 路径 | 说明 |
| :--- | :--- | :--- |
| **主板型号** | `XiaoXiaoYa Horn Main EE V3 20180310` | 底部拆掉圆贴纸与螺丝即可开启 |
| **主控 SoC** | **Amlogic A113X** (`axg_s420_v1`) | 四核 ARM Cortex-A53 (`aarch64`)，未开 Secure Boot，U-Boot 开放 |
| **内存 / 闪存** | 256MB DDR3 (`H5TQ2G63GFR`) / 256MB SLC NAND (`MX30LF2G18AC-TI`) | `/data` 为可写 UBIFS 分区，约 `110.8 MB` 可用空间 |
| **操作系统** | Buildroot Linux `4.9.54 aarch64`（Rokid OS） | `glibc 2.23`、`systemd`、`PulseAudio`、`/` 为只读 `squashfs` |
| **无线模组** | `AP6212A` | 2.4G Wi-Fi（`dhd.ko`）+ 蓝牙 4.1（`/dev/ttyS1`、`bsa_server`、`bt_demo`） |
| **扬声器功放** | `ESMT AD82584F` → `hw:0,2` | `S16_LE` / `2ch` / `48000Hz`，硬件主音量 `amixer Master`（`0~255`），PulseAudio `pacat` / `paplay` |
| **麦克风阵列** | PDM 多硅麦 + 硬件回采 → `hw:0,3` | `S32_LE` / `8ch` / `48000Hz`（已开启 `Loopback Enable` 硬件回声消除参考通道） |
| **RGB 灯环** | 12 颗全彩 RGB LED（I2C-1 `0x3f` `SN3236`） | 整帧写入 `/sys/class/leds/rgb_global/pixel`（36 字节 BGR），详见 §5 |
| **按键背光** | 4 颗单色 LED（顶部按键背光） | `sys-led`=音量+、`net-led`=音量−、`xmla-led`=麦克风、`remote-led`=播放/暂停，详见 §5 |
| **实体按键** | 顶部 4 颗机械按键 → `/dev/input/event2` (`adc_keypad`) | `113` (`KEY_MUTE`)、`114` (`KEY_VOLUMEDOWN`)、`115` (`KEY_VOLUMEUP`)、`116` (`KEY_POWER`) |
| **调试串口** | 主板底部立式 Micro-USB 口 | 实测为 3.3V TTL UART（`115200 8N1`），直出 BL1/BL2/U-Boot/Linux 控制台 |

---

## 2. 免刷机持久化方案（零变砖风险）

不改动只读根分区 `/` 与 NAND 引导分区，所有程序与配置均放在可写的 `/data` 分区：

1. **开机自启钩子**：原厂 `/etc/rc.local` 会在开机时检查 `/data/burn-in/burn.sh` 与 `/data/test.wav`，若同时存在则以 `root` 权限执行 `burn.sh`。
2. **静态二进制部署**：利用该机制在 `/data/bin/` 启动静态编译的 `aarch64` **Dropbear SSH** 与自研 AI 主程序，并停止原厂封闭业务服务（保留 `net_manager`、`pulseaudio` 及按需保留 `bsa_server`；`turenproc` 不再停用，现作为原厂唤醒引擎保留，见 §3）。
3. **无损还原**：删除 `/data/burn-in/burn.sh` 或 `/data/test.wav` 后重启即可恢复出厂状态。

---

## 3. 系统架构与功能规划

计划采用 **单个静态编译 Go 二进制（`CGO_ENABLED=0 GOOS=linux GOARCH=arm64`）**，通过 Docker 交叉编译后直接部署至 `/data/bin/xiaoya-ai`，内嵌 Web 管理后台与最新 CA 根证书（避免老系统证书过期问题）：

* **音频管线**（全部走原厂收音链，我方不碰原始麦克风）：
  * 采集：原厂 `turenproc` 独占麦克风阵列，其前端（波束成形 + 基于 CH6/7 功放回采的 AEC + 降噪 + VAD）处理后的 `16kHz` 单声道浮点流由调试口 `127.0.0.1:30003` 截获，`xiaoya-ai` 转换为 `S16_LE`（增益 + 软限幅）后按路由策略送入会话；
  * 对话：通过 WebSocket 直连 **Gemini Live API**（`gemini-3.8-live`），支持端到端语音流、实时打断（`interrupted`）与 Google 实时搜索；
  * 播放：将 Gemini 返回的 `24kHz` 单声道 `S16_LE` PCM 实时送入 `pacat` 播放。
* **实体交互与 12 颗 RGB 灯环状态机**：
  * `KEY_POWER`（播放/暂停键）：任意发声时短按一键停止（闹钟响铃→停铃、音乐播放→暂停音乐、AI 播报/对话→立刻退出），安静待机时短按唤醒对话；长按一键切换蓝牙音箱模式；
  * `KEY_MUTE`：一键禁麦并亮红灯提示；
  * `KEY_VOLUMEUP` / `KEY_VOLUMEDOWN`：调节 `amixer Master` 硬件音量，同时灯环实时展示音量进度条；
  * 状态灯效（固定方案）：待机白色常亮、连接/思考蓝色闪烁、聆听绿色常亮、说话蓝色常亮、禁麦红色、蓝牙紫色，细节见 §5。
* **语音唤醒与收音（原厂 turen 引擎，唯一路径）**：
  * `turenproc.service` 常驻不停止，独占麦克风阵列：本地监听「晓雅晓雅」的同时持续运行原厂前端处理链；`xiaoya-ai` 只做两个订阅——事件口 `127.0.0.1:30200`（连接后须先发 1024 字节 `turen.client` 报头注册，事件类型 `20` = `LocalAwake`）与处理后音频截获口 `127.0.0.1:30003`；
  * 截获口默认不开：`burn.sh` 开机时把原厂配置目录复制到可写的 `/data/workdir_asr_cn`、将 `ctc.xyxy.cfg` 的 `start.server` 改为 `30003,30017`，再 bind mount 顶替回 `/system/workdir_asr_cn` 并重启一次 `turenproc` 使其生效（零刷机、重启即还原）；
  * 「单刀双掷」实现为路由策略：截获流常年流动，未唤醒时帧在 `xiaoya-ai` 内直接丢弃（turen 照常听唤醒），唤醒开会话后帧改道送 Gemini，会话结束停送——没有麦克风交接、没有停/启 turenproc、唤醒后零交接延迟；因 AEC 在原厂链内完成，放音乐时照样能唤醒与语音控制；
  * 自研 `sherpa-onnx` KWS 与 `arecord` 裸采集路径已整体删除（常驻约 34% CPU、唤醒与降噪效果均不及原厂），不留兼容。
* **内置 Web 管理后台（`http://<音箱IP>:8080`）**：
  * 配置 **Gemini API Key**、模型、音色、系统提示词（人设预设切换）与 Google Search 联网开关；
  * 音量滑块、静音、RGB 灯环亮度/颜色与夜间关灯时段设置；
  * 蓝牙音箱（A2DP Sink）一键开关；
  * 实时对话转写记录、网页文字输入直发语音播报、设备内存/Wi-Fi 状态监控。

---

## 4. 8 通道麦克风阵列实测分析（`hw:0,3`）

该设备由原厂 `turenproc` 独占打开，我方不直接采集；下表为早期逆向实测得到的硬件通道分布，也是理解原厂前端（波束/AEC 参考来源）的依据：

| 通道 | 物理映射 | 数据特征 |
| :--- | :--- | :--- |
| **CH0 ~ CH3** | **4 颗有效硅麦**（PDM 阵列） | `sample >> 16` 对应标准 16-bit 电平；CH0/CH1、CH2/CH3 呈成对空间相关；原厂配置增益 4.5，作波束成形输入 |
| **CH4 ~ CH5** | **悬空未接通道**（PDM lane 2） | CH4 与 CH5 数据完全一致，存在显著启动瞬态与杂散耦合，原厂亦不用 |
| **CH6 ~ CH7** | **硬件回采参考通道**（TDM-C → Loopback） | 静默时为严格 `0`，放音时精确回采 `AD82584F` 功放输出波形；原厂 AEC 以此为参考减去自家放音（放音乐可唤醒的原因） |

* 原厂处理链（`libr2ssp`）：8 通道 48kHz/32bit 原始帧 → 波束成形 → AEC → 降噪 → VAD → 16kHz 单声道浮点流，一路喂本地唤醒引擎，一路由 30003 调试图截获（见 §3）。线上浮点未归一化（实测语音峰值可达标称满量程约 25 倍），转 `S16_LE` 需增益加软限幅。

---

## 5. LED 灯环与按键背光（`SN3236`）控制说明

### 灯环：整帧接口 `rgb_global/pixel`

灯环为 12 颗 RGB LED，由 `SN3236`（I2C-1 地址 `0x3f`）驱动。**不能**用单通道 sysfs 节点（`rgb00..11_{red,green,blue}/brightness`）接管灯环：原厂灯光栈（Lua `light` 应用 → `rokidlight` → `lumenflinger` 渲染守护进程 → HAL `libled_array.default.so` 的 `write_pixls`）走的是整帧通道，逐通道写抢不到灯环，还会触发驱动逐次 `printk` 刷爆串口控制台（程序启动时已将控制台日志级别压到 1 缓解，`dmesg` 不受影响）。

正确接口是向 `/sys/class/leds/rgb_global/pixel` 写入一帧：

* 帧长 ≤ 36 字节且为 3 的倍数：12 颗 LED × 3 字节，**每颗按 B、G、R 顺序**排列；
* 写入静态帧即接管灯环（覆盖开机旋转动画）；全零帧 = 熄灭；
* `rgb_global/brightness` 一次性固定为 255，实际亮度（含夜间模式调暗）由软件缩放帧字节实现。

### 当前灯光信号方案（固定）

| 状态 | 灯效 |
| :--- | :--- |
| 待机 | 白色常亮 |
| 音乐播放 | 6 频段对称动态霓虹均衡器（随实时音频旋律与节拍变色律动） |
| 退出收尾（告别后断连前） | 暗白色常亮 |
| 闹钟响铃 | 暖橙白脉冲 |
| 连接中 / 思考中 | 蓝色闪烁（2.5Hz） |
| 聆听（用户说话） | 绿色常亮 |
| AI 说话 | 蓝色常亮 |
| 禁麦 | 红色常亮 |
| 蓝牙模式 | 紫色常亮 |
| 错误 | 橙红脉冲 |
| 音量调节 | 12 颗灯条 overlay（1.5 秒） |
| 灯环演示 | 彩虹旋转（2.5 秒） |

### 按键背光（4 颗单色 LED）

顶部 4 颗按键各有一颗背光 LED（sysfs 名与按键的对应为实测结果，与命名无关）：

| sysfs | 按键 |
| :--- | :--- |
| `sys-led` | 音量 + |
| `net-led` | 音量 − |
| `xmla-led` | 麦克风（静音） |
| `remote-led` | 播放/暂停（电源键） |

行为：按下任意键时对应背光闪亮 300ms 作为按压反馈；**麦克风背光在静音期间常亮**（无论静音来自按键还是网页后台），其余时间背光全灭。

---

## 6. 构建、部署与 Web 管理后台

### 编译与测试（Docker 交叉编译）
本机无需安装 Go，执行构建脚本即可自动拉取最新 Mozilla CA 根证书、运行全部单元测试并静态编译 `aarch64` 可执行文件至 `dist/xiaoya-ai`：

```sh
./scripts/build.sh
```

唤醒与收音全部由原厂 `turenproc` 系统服务承担，无额外组件需要构建；其配置搬迁与截获口开启由 `burn.sh` 在开机时自动完成（见 §3）。

### 一键部署至音箱
上传 `dist/xiaoya-ai` 到 `/data/bin/xiaoya-ai`，更新开机自启脚本 `/data/burn-in/burn.sh`（停用原厂封闭服务、保留 Dropbear SSH 与 PulseAudio），并立即拉起服务：

```sh
./scripts/deploy.sh root@10.0.0.110
```

### Web 管理后台 (`http://10.0.0.110:8080`)
* **快捷控制**：开始对话/打断、结束对话、禁麦开关、蓝牙 A2DP 音箱切换、硬件主音量滑块（有效线性区间 `120~220`，避开静音死区与功放削波失真区）、提示音与灯环演示；
* **Gemini Live 配置**：API Key（脱敏存储）、自定义 Base URL / HTTP/SOCKS5 代理、模型选择（`gemini-3.8-live` / `extended-thinking` / `gemini-2.5-flash-native-audio-latest`）、官方音色选择（含 `zh-CN` 扩展音色与 30 种标准音色）、默认小雅管家系统提示词、Google Search 开关、后台委托决策模型（默认 `gemini-3-flash-preview`）与 **SearXNG 局域网搜索服务地址**；
* **音乐页（汽水音乐 `sodam-svc`）**：配置局域网 `sodam-svc` 地址（如 `http://10.0.0.20:8377`）、网页扫码登录汽水音乐、专辑封面与可拖动定位的播放进度条、实时滚动歌词、听歌模式（个性推荐 / 专注 / 助眠 / 深夜EMO 等语音与网页直选及语音查询；说「播放音乐」默认开启每日刷新推荐电台；模式电台队列自动续批并整批预缓存、无尽连播）、当前播放列表内跳播切歌、上一首/暂停/继续/下一首/停止、搜索与单曲播完自动停止；
* **任务页（定时任务 / 闹钟 / 提醒）**：统一管理闹钟响铃（`ring`）、语音提醒/倒计时（`speak`）、定时放歌（`play_music`）、定时静默关闭音乐（`stop_music`）、定时 AI 指令（`agent`），支持手动新建、启停开关、立即测试执行、停铃与自定义铃声上传/试听；发声类任务若当前音量低于 75% 会自动临时提音至 75% 并在结束后恢复原音量；同时暴露标准 REST API（`GET/POST/DELETE /api/tasks`、`POST /api/tasks/{toggle,run,dismiss}`）供外部 Webhook 或 Muse 读写；
* **离线语音唤醒与开机音效**：待机时原厂 turen 本地监听「晓雅晓雅」（后台仅一个启用开关）；开机在 Gemini Live 联网握手就绪后本地播放原厂 `/etc/activation/custom/res/startup0.ogg`；
* **灯效与调试**：灯环亮度/配色/夜间关灯时段、按键与对话提示音开关；「系统」页带收音管线调试面板（30003 截获连接状态、块速率、当前电平 RMS/峰值、30200 事件通道、音频路由）；
* **实时转写与文字播报**：通过 SSE 实时展示语音识别与 AI 回复文字，并支持网页直接输入文字触发语音播报。

### 局域网 SearXNG 搜索服务（零费用、无限次）
在局域网主机或 NUC 上通过 Docker 启动 [`searxng/`](searxng/docker-compose.yml)（已开启 JSON 输出并关闭限流），再在音箱 Web 后台填写 `http://<主机IP>:8080` 即可供 `web_search` 工具调用：

```sh
cd searxng && docker compose up -d
```

---

## 7. 开发路线图

- [x] **Phase 1 — 硬件探索与无线接管**
  - 确认 A113X UART 串口、`256MB` 内存与 `/data` 免刷机自启入口
  - 部署静态 `aarch64` Dropbear SSH
  - 实测验证 8 通道录音、PulseAudio 放音、12 颗 RGB 灯环、4 颗实体按键与蓝牙 A2DP 音箱模式
- [x] **Phase 2 — 核心 Go 程序 (`xiaoya-ai`) 与 Web 管理后台**
  - 完成 `hw:0,3` 8 通道硅麦与硬件回采分析（早期自研采集/降采样/NLMS AEC 路径已在 Phase 3 整体退役）
  - 4 键监听（含电源键长按切换蓝牙）、12 颗灯环 20FPS 动画引擎、蓝牙模式切换、硬件音量控制
  - 接入 Gemini Live API 实时双向语音流（内嵌最新 CA 证书与代理支持）+ 内嵌 Web 管理界面（`:8080`）
- [x] **Phase 3 — 本地离线唤醒与原厂收音链接管**
  - [x] 逆向原厂 turen 唤醒事件协议（30200 事件订阅）并实测唤醒效果远胜自研
  - [x] 逆向原厂前端调试截获口（30003 BF.out）：配置搬迁 `/data` + bind mount 开启，会话收音改吃原厂处理后的流（波束 + AEC + 降噪），AEC 实测过关（大声放音残音不高于房间底噪）
  - [x] 删除自研 `sherpa-onnx` KWS、`arecord` 裸采集与麦克风分时交接：turenproc 常驻唯一收音路径，「单刀双掷」落为路由策略
- [ ] **Phase 4 — 工具调用与智能家居联动**
  - [x] 工具路由框架落地（`internal/app/tools.go` 注册表 + 异步分发），已内置 `end_conversation`（结束对话）、`set_volume`（`120~220` 线性音量调节）、`switch_persona`（对话内临时人设切换，唤醒/重启自动恢复默认小雅管家）、`get_weather`（Open-Meteo 实时与 3 日预报）、`web_search`（可配置局域网 SearXNG `general`/`news` 频道 + 网页正文摘录）、`control_music`（汽水音乐点歌/暂停/继续/切歌/停止）、`manage_task`（统一任务/闹钟/倒计时/提醒管理）、`get_stock_quote`（Yahoo/Nasdaq 双源股价）、`get_exchange_rate`（欧洲央行/exchangerate-api 双源汇率）、`get_air_quality`（Open-Meteo CAMS 空气质量）、`convert_units`（本地精确单位换算，oz 与 fl oz 严格区分）
  - [x] 统一任务调度引擎（`internal/tasks`，持久化 `/data/xiaoya/tasks.json`）：NTP 校时保护、开机检测完成后启动调度器、DST 夏令时安全重复周期、支持 `ring`/`speak`/`play_music`/`stop_music`/`agent` 五类动作、原厂/自定义铃声上传与试听、发声任务临时提音至 75% 并自动恢复，并提供 `/api/tasks*` REST API 供外部 Webhook / Muse 读写
  - [x] 混合决策架构：Live 只负责对话 + 一个 `delegate_to_agent` 转交工具，后台默认 `gemini-3-flash-preview`（`internal/decider`，支持单轮多工具并行执行复合指令、候选模型自动降级、`google_search` 关闭时单次直答），Live VAD 调优（`END_SENSITIVITY_LOW` + `1200ms` 静音判定）与播报排空收尾
  - [x] 汽水音乐端到端落地：PVE Docker 部署 `sodam-svc`（`medium` 音质 + 下一首自动预缓存），音箱侧本地解码播放（sodam-svc 只供原始 m4a，音箱 demux+faad 解码+重采样 48kHz，`internal/music`）、对话自动暂停/恢复仲裁、点歌/切歌后自动退出对话、Web 后台「音乐」页扫码登录与播控
  - [x] 原厂开机音效：Gemini Live 联网就绪后本地播放 `/etc/activation/custom/res/startup0.ogg`
  - 通过 Gemini Function Calling / MCP 接入 Home Assistant 与局域网设备控制
- [ ] **Phase 5 — 多助手分流（小雅小雅 / 贾维斯）**（注：魔镜魔镜为助手自行添加、用户从未要求，2026-12-11 已移除）
  - 三唤醒词分流：本地命令层、Gemini 对话与数字管家、Muse 代理（Gadget SDK），设计见 [`docs/voice-assistants.md`](docs/voice-assistants.md)
- [ ] **Phase 6 — 工具执行下沉 NUC（MCP 式工具服务）**
  - 查询类工具迁至 NUC 工具服务，音箱经 `tools/list` + `tools/call` 动态获取声明与执行结果，此后加查询类功能不再刷机；设计与待规划项见 §9

---

## 8. 本地与音箱端调试速查

### SSH 连接与音箱 `/data` 目录现状
* **免密 SSH**：`ssh root@10.0.0.110`（已配置本机 `~/.ssh/id_ed25519` 公钥认证）
* **已部署文件**：
  * `/data/bin/{dropbear,dropbearkey,scp}`（静态 `aarch64` SSH 组件）
  * `/data/ssh/dropbear_ed25519_host_key`
  * `/data/burn-in/burn.sh` + `/data/test.wav`（开机自启钩子）
  * `/data/workdir_asr_cn/`（原厂 turen 配置的 `/data` 副本，`burn.sh` 播种并 bind mount 顶替，含开启 30003 截获口的 `ctc.xyxy.cfg`）
  * `/data/hwtest/hwtest.sh`（对应本地 [scripts/hwtest.sh](scripts/hwtest.sh)）

### 硬件测试脚本 (`scripts/hwtest.sh`)
```sh
# 停掉原厂灯光/语音服务（保留 Wi-Fi、PulseAudio、蓝牙）
ssh root@10.0.0.110 /data/hwtest/hwtest.sh stop-rokid

# 灯光测试（12 颗 RGB 灯环演示 / 指定颜色 / 关灯）
ssh root@10.0.0.110 /data/hwtest/hwtest.sh led-demo
ssh root@10.0.0.110 /data/hwtest/hwtest.sh led-set 0 180 255
ssh root@10.0.0.110 /data/hwtest/hwtest.sh led-off

# 顶部 4 个实体按键监听（实时打印键值 + 灯环联动）
ssh root@10.0.0.110 /data/hwtest/hwtest.sh btn-watch

# 蓝牙状态查询与 A2DP 音箱模式开关
ssh root@10.0.0.110 /data/hwtest/hwtest.sh bt-info
ssh root@10.0.0.110 /data/hwtest/hwtest.sh bt-speaker-on
ssh root@10.0.0.110 /data/hwtest/hwtest.sh bt-speaker-off

# 调整硬件主音量（范围 0~255，默认 228 偏大，室内建议 150~170）
ssh root@10.0.0.110 "amixer set Master 160"
```

### 原厂 `systemd` 服务裁剪参考
* **可停用的 Rokid 业务服务**：`light.service`、`lumenflinger.service`、`activation.service`、`zygote.service`、`cmccmqtt.service`、`mqtt.service`、`homebase.service`、`voiceip.service`、`track.service`、`pivotdb.service`、`servicemanager.service`、`ota.timer`
* **必须保留**：`turenproc.service`（原厂唤醒引擎 + 唯一收音处理链，常驻运行；`burn.sh` 仅在开机时为搬迁配置重启它一次，`xiaoya-ai` 从不停它，只订阅 30200 事件口与 30003 截获口）
* **需要保留的基础服务**：`net_manager.service`（Wi-Fi 联网）、`pulseaudio.service`（音频输出）、以及按需保留的 `bsa_server.service`（蓝牙音箱模式）

---

## 9. 规划中：工具执行下沉 NUC（MCP 式工具服务）

> 状态：方向已定（2026-12-09），**未实施**。需仔细规划后单独开一轮重构，不与日常修补混做。

### 动机

- 工具目前编译在音箱二进制里：2026-12-09 一天之内，为股价、汇率、单位换算、搜索连续刷机四五次——改工具逻辑、改工具声明（手册）都要 `dd` 写入 + 重启音箱。音箱是 A53 + 256MB，迭代成本全耗在刷机上。
- 「服务跑 NUC、音箱做瘦客户端」已被验证可靠：汽水音乐 `sodam-svc`、SearXNG 都是这个模式。本节把该模式推广到全部查询类工具：音箱孱弱的 CPU/内存只跑原厂收音链、Gemini 会话与播放，工具执行全部离开音箱。

### 设计要点

- NUC 新增工具服务（Go，Docker 部署，暂名 `tools-svc`），借 MCP 的形提供两个接口：`tools/list` 返回工具声明（名称、四段式说明、参数 schema），`tools/call` 执行并返回结构化结果。
- 音箱在会话建立时拉取 `tools/list` 并缓存，与本地工具合并成一张表交给决策层（decider 的工具表本来就是逐请求动态构建的，天然适配）；拉取失败时用上次缓存，缓存也没有则查询类工具整体缺席，本地功能（唤醒、音量、音乐、任务）不受影响。
- **声明即手册**：声明文本此后只存于工具服务，改手册 = 重启服务，不再刷机。声明延续四段式标准（作用 / 何时必须调用 / 何时不调用 / 调用方式），并鼓励在说明里给标准范例（few-shot）。
- 执行留在 NUC 的收益：多源查询可并行 fan-out、结果可缓存、TLS 与 JSON 解析开销离开音箱；同一套工具可被其他助手（如 Muse「贾维斯」）复用；将来可接入第三方现成 MCP 服务（如日历），凭证只存 NUC、永不上音箱——这正是数字管家（Google Calendar 等）的落点。

### 工具切分

- **搬 NUC**：`get_weather`、`get_stock_quote`、`get_exchange_rate`、`get_air_quality`、`web_search`、`convert_units`——纯查询/计算类；其实现包（`internal/weather`、`internal/stockquote` 等）本就是独立包，迁移以机械搬家为主。
- **留音箱**：`end_conversation`、`set_volume`、`switch_persona`、`manage_task`——设备动作与本地状态；`control_music` 本就是 `sodam-svc` 的 RPC 客户端，不动。

### 不变的原则

- 唤醒与本地控制永不依赖 NUC/网络：turen 唤醒、按键、音量、任务引擎全部留在设备侧。
- 降级语义不变：工具服务或某个数据源不可达 → 该工具返回结构化错误、模型致歉，不阻塞会话。
- 既有决策规则不变：「答案是需查或需算的数字必须走工具、模型禁止凭记忆报数」等规则继续有效，只是工具表的来源从编译内置变为服务下发。

### 待规划（开工前定清）

- 协议细节：严格 MCP（JSON-RPC 的 `tools/list` / `tools/call`）还是借形的简化 HTTP API；版本与兼容策略。
- 声明刷新时机：每会话拉取 / 定时刷新 / 服务端变更通知；缓存有效期与逐级降级链。
- 局域网内是否加共享 token 鉴权，防止同网段其他设备误调、乱调。
- 工具配置归属：代理、SearXNG 地址、各类 key 从音箱 `config.json` 迁到服务侧后的管理方式（env / compose / 小管理页）；工具启停开关怎么做。
- decider 本体是否也下沉：它需要近 6 轮对话上下文，下沉则上下文要过 RPC；或一期只搬执行、决策留音箱。
- 超时与并行：单工具调用超时、decider 并行多调用时服务端的并发上限。
- 第三方 MCP 服务接入的信任边界：只接自己部署的，还是也允许外部服务。

