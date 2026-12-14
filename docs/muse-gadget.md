# 小雅接入 Muse（Gadget SDK）设计与进度

> 状态：Phase 0 进行中（2026-12-14，Muse）。本文是本功能
> 的唯一进度记录：每个 Phase 的改动在同一 commit 里更新本文
> （改了什么 / 为什么 / 怎么验证的 / 已知限制 / 下一步），
> 供 Muse 与 Antigravity 轮流接手时参考。
> 旧文档 `docs/voice-assistants.md` 是 turen 时代的设计，
> 与现代码（自研 frontend + microWakeWord + Sherpa 快捷词）
> 已对不上；Muse 相关内容以本文为准。

## 1. 目标与形态

一台音箱两个云端入口并存，互不替换：

| 唤醒词 | 去向 | 形态 |
| --- | --- | --- |
| 小雅小雅 | Gemini Live | 实时对话 + 工具（现状不变） |
| 贾维斯（暂定） | Muse | Gadget SDK 实时语音通话，办事为主 |

- 通道：官方 Muse Gadget SDK（facebookincubator/muse-gadget-sdk，
  Apache-2.0）的 Linux Device SDK（Python 服务 `musegadget`）。
  不自研协议客户端：BLE 配对 v5 + Noise XX + token 轮换
  只在官方 Python 实现里维护。
- 部署：`musegadget` 不跑音箱（A113X 215MiB RAM，且控制连接
  带 `system.run`，不能给音箱 root）。官方无 Docker 镜像/
  compose，installer 假设 systemd 宿主。定版形态：
  **宿主机配对一次 + Docker 容器常驻运行**。配对走 BLE，
  容器里做要 host 网络 + D-Bus 挂载 + 特权，属自找麻烦；
  配对后运行期只走 wss，不需要蓝牙。先在台式机以无 sudo
  的 `muse` 账户 installer 配对验证（台式机有 BLE
  peripheral），最终把配对状态（identity.json +
  pairing.json + sdk_token）拷进 NUC 的 Docker 容器
  （沿 sodam-svc 的 compose 模式，状态目录与 commands.d
  挂 volume），NUC 本身不需要蓝牙
  （SDK `linux/docs/raspberry-pi-2-headless.md`）。
  多用户即一人一个容器。容器镜像自建：pip 装 musegadget
  包、入口直接跑 service（不用 systemd），桥服务同
  compose 或同容器，实施时定。
- 音箱是外设：xiaoya-ai 经局域网 WebSocket 把麦克风帧送到
  NUC 桥服务，桥服务升采样后喂 SDK `VoiceCall`；回复 PCM
  与转写事件下行回音箱播放/显示。

## 2. 与现代码的接点（2026-12-14 核对 origin/main 1076e66）

- 唤醒路由：`internal/app/controller.go:onWakeWord(keyword)`
  已按词面分流——先 `handleLocalVoiceCommand`（Sherpa
  快捷词），不命中才开 Gemini 会话。“贾维斯”在此加分支。
- 麦克风：`internal/wake` 客户端给 16kHz 单声道 s16le
  40ms 帧（AEC 已在 frontend 内完成，WebRTC AEC3 实测
  稳定）。Muse 上行要 24kHz，升采样放 NUC 桥侧。
- 播放：`internal/audio.Playback` 本就是 24kHz PCM，
  Muse 回复 PCM 直接 `WritePCM`，零重采样；打断用
  现有 `Flush()` + SDK `VoiceCall.barge_in()`。
- 主要改造点：`Controller.session` 现为 `*gemini.Session`
  写死，`onMicFrame`/空闲超时/LED/音乐暂停恢复都围着它。
  抽 `voiceSession` 接口（SendAudio/Close/Kind），两后端
  共用状态机（Connecting/Listening/Thinking/Speaking）、
  preroll 丢唤醒词规则、45s 空闲退出（与 gadget 客户端
  默认 45s idle / 300s 总上限对齐）。
- Muse 主动侧：gadget 广告命令（speaker.say/音乐/音量/
  状态）转发音箱现成 `/mcp`（鉴权已 fail-close）或
  `/api/tts`；夜间休眠拦截已在 `Controller.SpeakTTS` 内，
  不另造。

## 3. 已知限制（设计时已接受）

- 同一 VM 同时只有一个语音通话：音箱呼叫可能顶掉手机端
  Muse 语音会话，反之亦然，无解。
- `/voice/realtime` 须服务端准入，客户端绕不过；SDK 为
  爱好者条款，无 SLA。Gemini 路径保留不动，Muse 是并行
  入口不是替换；准入不过则退到 send_chat + TTS 异步形态。
- 通话为有限时长一次性会话（默认 45s idle / 300s 总，
  无重连）；长任务靠 Muse 后台继续 + 主动播报回音箱。
- 夜间休眠前端停麦，“贾维斯”同样喊不醒，与小雅小雅一致。

## 4. Phase 计划与状态

### Phase 0：验证通道（进行中，2026-12-14）

- [x] SDK 调研笔记更新到上游 ef2a01ac（见 §5）
- [x] 台式机配对条件核对：蓝牙 hci0 peripheral 角色可用，
  `muse` 账户无 sudo，Arch 系在 SDK 支持名单
- [ ] 用户在 gadgets.muse.ai 建 SDK token，台式机跑
  installer（`--run-as muse`，token 交互式安全输入），
  Muse app 开发者模式 10 分钟窗口内配对
  （2026-12-14：用户不在家，配对须手机在台式机蓝牙
  范围内，等回家；其余准备已先行，见变更记录）
- [ ] WAV 进出跑通一次真实 VoiceCall，验证服务端准入、
  回复音频、转写事件、首声延迟
- [ ] NUC 最终宿主形态定版（Docker vs LXC）与配对状态
  迁移路径；注：Muse 目前无 NUC/PVE 的 SSH 权限，
  部署需用户执行或授权

验收门：真实通话成功才进 Phase 1；准入失败则改走
send_chat + TTS 形态并更新本文。

### Phase 0.5：提醒播报先行（配对后即可，未开始）

核心用例不需要唤醒词和声纹：配对一通，gadget 命令
speaker.say（commands.d drop-in，exec 转发音箱
/api/tts）就能让 Muse 到点出声播报，零音箱代码。
先交付这个验证日常价值，语音通话桥（Phase 1）随后。
太太的实例同理，配对后即有她自己的提醒播报。

### Phase 1：音频桥 + 音箱后端（未开始）

NUC 桥服务（subclass SDK `Service`，局域网 WebSocket +
token 鉴权）+ 音箱 `internal/muse` 客户端 + Controller
后端抽象；网页后台按钮手动触发，`config.Muse` 配置
（开关如实、token 脱敏）。验收：真人 1m/3m、首声延迟、
播放中打断、音乐暂停/恢复、NUC 断电报错且 Gemini
不受影响。

### Phase 2：唤醒词（未开始）

候选三条，实施时实测选一（用户 2026-12-14 表示
Hey Muse 也行；建议顺序：先试官方库，零训练成本，
集成或召回不达标再自训 hello muse）：

1. Sherpa 关键词“贾维斯”：加一行词表即验证全链，
   延迟/远场召回待证。
2. 自训 microWakeWord“hello muse”（2026-12-14
   用户提出）：复用现有 beam 训练管线（TTS 正样本
   + 家人真人录音 + 负样本），与小雅小雅音节完全
   不重叠、语义直白；风险是家人英文发音差异、
   电视/歌词里 hello 高频出现误触发、music/museum
   近音混淆，负样本须重点覆盖。8 lane × 双模型
   CPU 实测后决定是否常开双模型。
3. 官方 “Hey Muse” 检测库 libmuse_wakeword.so
   （SDK 自带，aarch64 约 170KB、约 0.4% 单核）：
   现成模型免训练，但词是 hey muse 不是 hello muse，
   且要在 frontend 里集成闭源库、与现有 8 路 beam
   链的接法待研。

唤醒词只决定“找 Muse”，找谁的 Muse 由声纹路由
（Phase 4），所以词本身不用带人名。验收：真人
多方向、放歌中唤醒、长时误触发、180/200/220
三档打断不自打断。

### Phase 3：Muse 主动播报与控制（未开始）

gadget 命令转发音箱 MCP（speak_tts/音乐/音量/状态），
夜间休眠默认拦截、显式 urgent 才打断。

**核心用例（2026-12-14 用户定）：音箱播报各自的提醒。**
每人的 Muse 到点经自己的 gadget 实例调 speaker.say，
桥按实例身份知道是谁的提醒。设计要点：

- 播报带身份标识：不同 TTS 音色和/或灯环颜色区分
  是谁的提醒，必要时带名字前缀；音色映射放桥配置。
- 仲裁沿用 SpeakTTS：放歌自动暂停、念完恢复；对话
  进行中不插话（排队或拒绝并回报 Muse）；夜间休眠
  默认不播、urgent 才打断，是否补播由各自 Muse 决定。
- 多条提醒同时到：桥侧串行队列，一条念完再下一条，
  不重叠出声。
- 隐私：提醒是出声广播，家里人都听得到；敏感内容
  由各自 Muse 判断只播“你有一条提醒”之类泛化说法，
  细节回手机看。桥不做内容审查。

### Phase 4：多用户（2026-12-14 用户提出：太太也要用）

SDK 原生单主人（一配对绑一账号一 VM），多用户靠桥层
自己搭：

- NUC 上一人一个 musegadget 实例：各自 SDK token、
  状态目录（MUSEGADGET_STATE_DIR 分开）、命令目录，
  用各自手机配对到各自 Muse 账号。桥服务按用户路由
  到对应实例；Phase 1 设计时把“用户”做成路由字段
  预留，加人不重构。
- 身份区分最终走声纹识别（2026-12-14 用户定：后续
  要上声纹）。过渡期先用显式短语（Sherpa 快捷词，
  如“贾维斯”默认用户本人、另一短语找太太的 Muse），
  声纹上线后短语保留为兜底/纠错入口。
- 声纹放 NUC 桥侧（2026-12-14 用户提出，定版）：
  音箱本来就要把麦克风帧送桥，桥对唤醒+首句音频
  算说话人嵌入（sherpa-onnx 嵌入模型，如 CAM++ /
  WeSpeaker 类，实施时选型实测）再路由开通话，
  preroll 缓冲期间完成。好处：NUC 算力跑大模型、
  注册样本库与阈值都在桥配置里、更新模型不用刷
  音箱、frontend 零改动。代价：首声多一段局域网+
  推理延迟（实测预算），且 NUC 挂了声纹与 Muse
  一起不可用——本来 Muse 就依赖 NUC，可接受；
  本地命令与 Gemini 不受影响。只用唤醒词本身太短，
  优先唤醒+首句。家人逐人注册样本（网页后台录入）。
  置信度门限：低置信不猜，回落默认用户或开口确认；
  误判串到别人的 Muse 是隐私事故，验收须测家人
  互串率与电视/访客误认率，不只看本人识别率。
- 前提：太太有自己的 Muse 账号并接受 Gadget SDK
  条款、建自己的 SDK token。单用户 Phase 0–2 先行，
  不等她。

## 5. SDK 调研结论（2026-12-08 首扒，2026-12-14 更新）

2026-12-14 复核上游 ef2a01ac（65 文件变更，大头是测试
与 command_guard 示例）：**公开 API 完全向后兼容，
2026-12-08 结论全部成立**——VoiceCall 24kHz PCM16LE
40ms 帧、服务端断句、回复音频+转写回设备、45s idle /
300s 总上限、半双工默认 + barge_in、服务端准入、
一 VM 一通话。增量要点：

- `VoiceCall(screen=False)` 为新默认，无屏音箱正好用
  默认；电视当通话屏时才考虑 screen=True。
- 新增 opt-in `examples/command_guard`：GuardedService
  在每条命令前做确定性策略，system.run 只放行字面
  只读命令、其余不执行，commands.d 命令放行。桥服务
  直接套它，再叠加无 sudo 专用账户。
- owner-guard：unpair/重新配对立即断会话与通话并清空
  状态目录（只留 identity/token 等）。硬约束：桥自己
  的状态不能放 /var/lib/musegadget。
- VM 选择优先配对时 app 所在的 VM：配对当天让 app
  停在目标 Muse 上。
- node id 一律 gadget-xxxxxx；app 配对开关改名
  “Allow community devices”；installer 自解 soft-rfkill；
  语音播放节奏修复（挂断不切尾字，桥上报排队字节数
  须如实）。
- 完整笔记在 Muse 侧 ~/workspace/muse-gadget-re/NOTES.md
  （含文件级引用），本文只留设计相关结论。

## 6. 变更记录

- 2026-12-14（Muse）：建本文；Phase 0 启动。核对现代码
  接点（§2）与台式机配对条件；NUC 无 SSH 权限一事记录
  在 Phase 0 待办。未改任何代码，未部署，未发声测试。
- 2026-12-14（Muse）：用户提出太太也要用，新增 Phase 4
  多用户设计（多实例 + 显式短语路由，§4）。
- 2026-12-14（Muse）：用户定身份区分后续上声纹识别，
  Phase 4 改为声纹为主、显式短语过渡与兜底，补置信度
  门限与互串率验收要求。
- 2026-12-14（Muse）：用户定核心用例为音箱播报各自
  提醒，Phase 3 补身份音色/灯色、串行队列、隐私泛化
  播报设计。
- 2026-12-14（Muse）：声纹识别定版放 NUC 桥侧计算，
  frontend 零改动；记录延迟与 NUC 依赖的取舍。
- 2026-12-14（Muse）：用户提出自训唤醒词 hello muse，
  Phase 2 改为三候选实测选一（贾维斯 Sherpa / 自训
  hello muse / 官方 Hey Muse 库）。
- 2026-12-14（Muse）：用户不在家，配对等回家。先行
  准备 muse-gadget-svc/（Dockerfile 钉 SDK ef2a01ac、
  compose 双用户、speaker.say 命令转发 /api/tts）；
  台式机实测镜像构建成功、容器内 musegadget info
  正常（未配对）、commands.load 识别 speaker.say、
  compose config 通过。未配对、未发声、未部署 NUC。
- 2026-12-14（Muse）：评估用音箱本身配对——不可行/
  不划算：音箱无 Python 与 dbus/gi 绑定（musegadget
  配对依赖 BlueZ GATT + GLib），蓝牙默认断电按需
  加载，AP6212A 的 BLE peripheral 能力未验证；且
  配对仍须手机在音箱旁，不解决人不在家的问题。
  维持台式机配对 + 状态拷容器。
- 2026-12-14（Muse）：Hey Muse 集成研究完成。
  结论：技术集成容易（源码构建、8 函数 C API、
  16kHz mono 与 selector 对齐、dlopen 进 wake bundle
  零新增依赖、触发走现有 IPC keyword="hey muse"），
  效果未知——官方模型卡召回只测合成语音（default
  73.9%、误唤醒 0.38/小时），真人/口音未测。
  路线：先离线 spike（交叉编译 ww-run + 回放
  TTS/家人录音/电视负样本，0.5–1 天），真人 3m
  正面召回门槛先定（建议 ≥90%），不达标转自训
  hello muse。喂 selector mono 一路先测 CPU/召回，
  不预设 8 路（selector 切换切碎唤醒词的风险同
  microWakeWord）；与 microWakeWord 并行、不替代
  Sherpa；模式开关照现行规则，夜间自然不听；
  电平用 score hook 离线扫 gain 标定。许可证
  Apache-2.0 + CC BY 署名，自用无障碍。
- 2026-12-14（Muse，用户拍板先记计划）：后台 TTS
  可换 Edge TTS——NUC 起 openai-edge-tts 容器
  （OpenAI 兼容 /v1/audio/speech，pcm 输出需
  ffmpeg tag），音箱 TTS 配置 base_url 改
  :5050、voice 用 zh-CN 神经音色（每人一音色
  正好做提醒身份区分）。代价：云端合成断网无声、
  文本出家门、延迟高于本地、接口条款灰色；
  Kokoro 留离线兜底。用户决定暂不部署。
- 2026-12-14（Muse）：Hey Muse 离线 spike 完成。
  脚本/数据在台式机 ~/workspace/tools/hey-muse-spike/
  （eval.py、results.json、data/，音频不进仓库）。
  构建：x86-64 build.sh 2.2s，lib 210928B；
  aarch64 交叉（现有 buildroot toolchain，CC/CXX/
  STRIP 指过去，--deps 复用归档）1.9s 一次通过，
  lib 161680B，依赖 libstdc++/libm/libgcc_s/libc，
  最高需 GLIBC_2.27、CXXABI_1.3.9，wake bundle
  已带 glibc 2.41、CXXABI 至 1.3.15，零新增依赖。
  回放（正样本 Edge TTS 为主，用户反馈 Kokoro
  合成效果不佳；12 音色 US/GB/AU/IN/SG × 3 语速，
  RMS 归一 -20dBFS，16k mono）：干净召回三档同为
  31/36（86%），max score 中位 0.83；失败集中在
  en-GB 两音色（Hollie 0/3、Oliver 1/3，分数
  ≤0.31），其余 10 音色 30/30。粉红噪声 10dB
  SNR default 12/12，0dB default 5/12、high 8/12。
  Kokoro 对照 4 音色 4/4。近音词负样本（Edge，
  12 词 × 6 音色）：default 误触发 8/72，集中在
  hello muse 3/6、hey museum 2/6、hey news 2/6、
  hey music 1/6，其余 0。真实录音负样本：
  test/negative 背景 13.0 分钟 default 1 次、
  music_resid 13.9 分钟 default 1 次、用户小雅
  小雅录音 0/4（样本短，误唤醒/小时不可靠，
  粗算量级与官方 0.38/小时同阶或更高）。
  已知限制：TTS 正样本只是代理，真人/家人
  口音召回未测，门槛（真人 3m ≥90%）未验证；
  GB 音色全军覆没提示口音敏感性真实存在；
  电平归一与 frontend 实际 feed gain 未对齐。
  下一步：家人真人录音（1m/3m/5m、多方向）离线
  回放定召回，过门槛再进 frontend 集成
  （dlopen、mono 一路先行）；不过转自训
  hello muse。未部署音箱、未发声、未改
  frontend 代码。
