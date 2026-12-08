# 晓雅 Mini (`AI-002`) — Gemini Live AI 智能音箱改造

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

* **音频管线**：
  * 采集：`arecord -D hw:0,3 -f S32_LE -r 48000 -c 8` → 提取主麦克风通道并 3:1 降采样为 `16kHz` 单声道 `S16_LE` PCM 流；
  * 对话：通过 WebSocket 直连 **Gemini Live API**（`gemini-3.8-live`），支持端到端语音流、实时打断（`interrupted`）与 Google 实时搜索；
  * 播放：将 Gemini 返回的 `24kHz` 单声道 `S16_LE` PCM 实时送入 `pacat` 播放。
* **实体交互与 12 颗 RGB 灯环状态机**：
  * `KEY_POWER`：按一下开始对话 / 打断 AI 播报；长按一键切换蓝牙音箱模式；
  * `KEY_MUTE`：一键禁麦并亮红灯提示；
  * `KEY_VOLUMEUP` / `KEY_VOLUMEDOWN`：调节 `amixer Master` 硬件音量，同时灯环实时展示音量进度条；
  * 状态灯效（固定方案）：待机白色常亮、连接/思考蓝色闪烁、聆听绿色常亮、说话蓝色常亮、禁麦红色、蓝牙紫色，细节见 §5。
* **语音唤醒（默认原厂 turen 引擎）**：
  * `burn.sh` 不再停 `turenproc.service`，由它独占麦克风阵列监听「晓雅晓雅」；`xiaoya-ai` 订阅其本机事件口 `127.0.0.1:30200`（连接后须先发 1024 字节 `turen.client` 报头注册，事件类型 `20` = `LocalAwake`）；
  * 麦克风分时复用：唤醒后停 `turenproc` 并启动 `arecord` 接管麦克风进行 Gemini 对话，会话结束再交回（`systemctl stop` 实测约 40ms，延迟被建连与唤醒应答掩盖）；静音/蓝牙模式下双方都释放麦克风；
  * 内置 `sherpa-onnx` KWS 保留为网页后台可切换的备选引擎（常驻约 34% CPU、唤醒效果不及原厂）。
* **内置 Web 管理后台（`http://<音箱IP>:8080`）**：
  * 配置 **Gemini API Key**、模型、音色、系统提示词（人设预设切换）与 Google Search 联网开关；
  * 音量滑块、静音、RGB 灯环亮度/颜色与夜间关灯时段设置；
  * 蓝牙音箱（A2DP Sink）一键开关；
  * 实时对话转写记录、网页文字输入直发语音播报、设备内存/Wi-Fi 状态监控。

---

## 4. 8 通道麦克风阵列实测分析（`hw:0,3`）

通过 [scripts/analyze_mic.py](scripts/analyze_mic.py) 对 `arecord -D hw:0,3 -f S32_LE -r 48000 -c 8` 采集的 32 位左对齐 PCM 数据进行静默态与 440Hz 播放回采测试，验证通道分布如下：

| 通道 | 物理映射 | 数据特征与处理策略 |
| :--- | :--- | :--- |
| **CH0 ~ CH3** | **4 颗有效硅麦**（PDM 阵列） | `sample >> 16` 对应标准 16-bit 电平；CH0/CH1、CH2/CH3 呈成对空间相关；支持 Web 后台切换 `avg4` 均值或单麦 |
| **CH4 ~ CH5** | **悬空未接通道**（PDM lane 2） | CH4 与 CH5 数据完全一致，存在显著启动瞬态与杂散耦合，**丢弃不用** |
| **CH6 ~ CH7** | **硬件回采参考通道**（TDM-C → Loopback） | 静默时为严格 `0`，放音时精确回采 `AD82584F` 输出波形，用于回声抑制（`guard` / `aec`） |

* **启动直流瞬态处理**：打开 `hw:0,3` 前 ~0.4s 存在 PDM 滤波器直流建立瞬态，程序保持 `arecord` 常驻运行、丢弃前 `~448ms` 数据，并在 3:1 降采样到 `16kHz` 后施加一阶 DC-blocking 高通滤波。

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

默认唤醒引擎为原厂 turen（随系统服务运行，无需额外构建）。仅当要在网页后台切换到内置 KWS 备选引擎时，才需另外执行一次 KWS 辅助程序与模型构建（基于 `sherpa-onnx` + WenetSpeech 3.3M int8 中文模型，编译为 `glibc 2.17+` 兼容的 `aarch64` 助手）：

```sh
./scripts/build-kws.sh
./scripts/deploy-kws.sh root@10.0.0.110
```

### 一键部署至音箱
上传 `dist/xiaoya-ai` 到 `/data/bin/xiaoya-ai`，更新开机自启脚本 `/data/burn-in/burn.sh`（停用原厂封闭服务、保留 Dropbear SSH 与 PulseAudio），并立即拉起服务：

```sh
./scripts/deploy.sh root@10.0.0.110
```

### Web 管理后台 (`http://10.0.0.110:8080`)
* **快捷控制**：开始对话/打断、结束对话、禁麦开关、蓝牙 A2DP 音箱切换、硬件主音量滑块、提示音与灯环演示；
* **Gemini Live 配置**：API Key（脱敏存储）、自定义 Base URL / HTTP/SOCKS5 代理、模型选择（`gemini-3.8-live` / `extended-thinking` / `gemini-2.5-flash-native-audio-latest`）、30 种官方音色、5 套内置人设预设、Google Search 联网开关；
* **离线语音唤醒**：待机时本地监听「小雅小雅」，唤醒引擎二选一——原厂 turen（默认，固定唤醒词）或内置 KWS（可自定义拼音唤醒词、阈值、Score 与 CPU 线程，参数仅此模式生效）；唤醒后播唤醒应答、亮绿灯并建立 Gemini Live 对话；
* **音频与灯效**：麦通道/增益、回声抑制模式（`guard` / `aec` / `none`）、8 通道实时电平监控、灯环亮度/配色/夜间关灯时段；
* **实时转写与文字播报**：通过 SSE 实时展示语音识别与 AI 回复文字，并支持网页直接输入文字触发语音播报。

---

## 7. 开发路线图

- [x] **Phase 1 — 硬件探索与无线接管**
  - 确认 A113X UART 串口、`256MB` 内存与 `/data` 免刷机自启入口
  - 部署静态 `aarch64` Dropbear SSH
  - 实测验证 8 通道录音、PulseAudio 放音、12 颗 RGB 灯环、4 颗实体按键与蓝牙 A2DP 音箱模式
- [x] **Phase 2 — 核心 Go 程序 (`xiaoya-ai`) 与 Web 管理后台**
  - 完成 `hw:0,3` 8 通道硅麦与硬件回采分析，实现 48kHz→16kHz 降采样、DC 消除及回声处理（`guard` / `NLMS AEC`）
  - 4 键监听（含电源键长按切换蓝牙）、12 颗灯环 20FPS 动画引擎、蓝牙模式切换、硬件音量控制
  - 接入 Gemini Live API 实时双向语音流（内嵌最新 CA 证书与代理支持）+ 内嵌 Web 管理界面（`:8080`）
- [ ] **Phase 3 — 多麦阵列与本地离线唤醒**
  - 利用 CH0~CH3 4 麦相位差实现波束成形 / DOA 声源定位（配合 12 颗灯环指向）
  - [x] 集成轻量本地离线唤醒词（`sherpa-onnx` 3.3M int8 Zipformer），实现「小雅小雅」免按键语音唤醒
  - [x] 逆向原厂 turen 唤醒事件协议并改为默认引擎（30200 事件订阅 + 麦克风分时交接），`sherpa-onnx` 降为备选
- [ ] **Phase 4 — 工具调用与智能家居联动**
  - 通过 Gemini Function Calling / MCP 接入 Home Assistant、闹钟提醒与局域网设备控制
- [ ] **Phase 5 — 多助手分流（小雅小雅 / 魔镜魔镜 / 贾维斯）**
  - 三唤醒词分流：本地命令层、Gemini 对话与数字管家、Muse 代理（Gadget SDK），设计见 [`docs/voice-assistants.md`](docs/voice-assistants.md)
  - 汽水音乐服务（NUC Docker）已完成第一阶段，见 [`sodam-svc/`](sodam-svc/)

---

## 8. 本地与音箱端调试速查

### SSH 连接与音箱 `/data` 目录现状
* **免密 SSH**：`ssh root@10.0.0.110`（已配置本机 `~/.ssh/id_ed25519` 公钥认证）
* **已部署文件**：
  * `/data/bin/{dropbear,dropbearkey,scp}`（静态 `aarch64` SSH 组件）
  * `/data/ssh/dropbear_ed25519_host_key`
  * `/data/burn-in/burn.sh` + `/data/test.wav`（开机自启钩子）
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
* **必须保留**：`turenproc.service`（原厂唤醒引擎，由 `xiaoya-ai` 按会话停/启以交接麦克风）
* **需要保留的基础服务**：`net_manager.service`（Wi-Fi 联网）、`pulseaudio.service`（音频输出）、以及按需保留的 `bsa_server.service`（蓝牙音箱模式）

