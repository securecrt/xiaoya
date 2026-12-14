package app

import (
	"context"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"xiaoya-ai/internal/airquality"
	"xiaoya-ai/internal/config"
	"xiaoya-ai/internal/forex"
	"xiaoya-ai/internal/gemini"
	"xiaoya-ai/internal/search"
	"xiaoya-ai/internal/stockquote"
	"xiaoya-ai/internal/unitconv"
	"xiaoya-ai/internal/weather"
)

// Tool routing framework, in the hybrid architecture:
//
//   - actionTools() is the registry of things the program can DO
//     (end the conversation, control music, query the calendar…).
//     Each entry is a gemini.FunctionDeclaration plus a handler.
//   - What the Live (voice) model sees depends on the agent mode
//     (liveTools()):
//     "delegate" — the Live model sees exactly one tool,
//     delegate_to_agent, and a backend model (internal/decider)
//     makes every tool decision over actionTools();
//     "direct" — the Live model sees actionTools() itself.
//   - connectSession passes liveTools()' declarations into the
//     session and wires dispatchToolCall as the gemini client's
//     OnToolCall. dispatchToolCall runs the handler, logs the
//     call, records it in the transcript (role "tool", shown in
//     the admin UI), and returns the result payload the client
//     sends back to the model. Unknown tools get an error payload
//     so the model can recover verbally instead of stalling.
//
// Handler contract:
//   - Handlers run asynchronously in their own goroutine spawned by
//     the gemini client (see answerFunctionCalls), so they do not
//     block incoming audio or turnComplete events, but must still
//     bound external I/O with a context timeout.
//   - Side effects that must wait for the model to finish speaking
//     (like closing the session) follow the pending-flag pattern:
//     set state now, let onGeminiTurnComplete act on it, and arm a
//     failsafe timer in case the turn never completes.
//
// To add a tool: write a handler method and add one entry to
// actionTools(). Music control, calendar/butler queries, Muse
// delegation and TV display all plug in here — in delegate mode
// they become available to the backend decider automatically.

type toolHandler func(args map[string]any) (display string, result gemini.ToolResult)

type toolDef struct {
	decl gemini.FunctionDeclaration
	run  toolHandler
}

// actionTools is the single source of truth for the action-tool
// set — the tools the backend decider chooses from (and, in
// direct mode, the tools the Live model itself sees).
//
// Declaration-writing standard (every tool, no exceptions): the
// deciding model can only act on what the declaration says, so
// each declaration must state four things explicitly —
//  1. what the tool does and its observable effect;
//  2. WHEN to call it, with concrete example utterances;
//  3. when NOT to call it (mere mentions, quotes, negations);
//  4. how to call it (what else happens in the same turn).
//
// Vague descriptions are the root cause of missed and false tool
// calls; precision here is the framework's accuracy layer.
// builtinSearchOn reports whether the model session already
// carries Google Search grounding. When it does, the self-hosted
// web_search tool is not declared at all: two search paths make
// the model pick the wrong one (and ours may have no backend
// configured). web_search stays for models/configs without
// built-in search.
func (c *Controller) builtinSearchOn() bool {
	return c.cfgMgr.Get().Gemini.GoogleSearch
}

func (c *Controller) actionTools() []toolDef {
	tools := c.allActionTools()
	if c.builtinSearchOn() {
		out := tools[:0]
		for _, t := range tools {
			if t.decl.Name != "web_search" {
				out = append(out, t)
			}
		}
		tools = out
	}
	if ext := c.mcpClientActionTools(); len(ext) > 0 {
		tools = append(tools, ext...)
	}
	return tools
}

func (c *Controller) allActionTools() []toolDef {
	return []toolDef{
		{
			decl: gemini.FunctionDeclaration{
				Name: "end_conversation",
				Description: "结束当前语音对话，让音箱回到待机状态（停止聆听、不再回复）。这是你执行「结束对话」的唯一手段：只口头答应而不调用本工具，对话不会结束。\n" +
					"【何时必须调用】当用户表达了结束本次对话的意图时必须调用，例如用户说：「退下」「退下去」「下去吧」「没事了」「你可以走了」「结束对话」「不聊了」「就这样吧」「先到这里」「再见」——只要结合上下文，用户是在向你告别或让你离开。\n" +
					"【何时不要调用】用户只是在谈话内容中提到这些词（讲故事、引用别人的话、讨论词语本身）、在向你提问、或明确表示不要结束（如「不要退下」）时，不要调用；用户只是停顿、思考或还没说完时，也不要调用。\n" +
					"【调用方式】调用本工具的同一回合内，先用一句话简短告别（例如「好的，再见」）。告别与调用必须同时发生，只说告别而不调用是错误的。调用后不要再提问，不要开启新话题。注意：点歌、调音量等工具执行后系统会自动结束对话，不要再调用本工具。",
				Parameters: &gemini.Schema{
					Type: "OBJECT",
					Properties: map[string]*gemini.Schema{
						"farewell": {Type: "STRING", Description: "你本回合要说的告别语原文（例如「好的，再见」），仅作记录；会话在你说完这句告别后自动关闭"},
					},
				},
			},
			run: c.toolEndConversation,
		},
		{
			decl: gemini.FunctionDeclaration{
				Name: "set_volume",
				Description: "调节音箱的播报和媒体音量（0% 到 100%），会直接改变硬件功放音量并点亮顶部灯环显示当前音量刻度。\n" +
					"【何时必须调用】当用户要求调整音量时必须调用，例如：「声音大一点」「大声点」「响一点」「声音小一点」「小声点」「轻一点」「音量调到50%」「音量设为一半」「音量调到80」「音量最大」「音量最小」。\n" +
					"【何时不要调用】用户只是在谈论音量、声音大小或别人说话声音太大，而不是让你调音箱音量时，不要调用。\n" +
					"【调用方式】根据用户要求填写 action（set/up/down/max/min）：明确给出数值或比例（如「一半」=50）时用 action=\"set\" 并填写 percent（0..100）；相对调大/调小时用 action=\"up\" 或 \"down\"，默认 step=15（幅度较大如「大很多」可填 25~30）；「最大/拉满」用 action=\"max\"；「最小/最低」用 action=\"min\"。",
				Parameters: &gemini.Schema{
					Type: "OBJECT",
					Properties: map[string]*gemini.Schema{
						"action":  {Type: "STRING", Description: "调节方式：set（设为指定百分比）、up（调高）、down（调低）、max（最大）、min（最小）"},
						"percent": {Type: "INTEGER", Description: "目标音量百分比（0..100），仅当 action=set 时使用"},
						"step":    {Type: "INTEGER", Description: "相对调节幅度百分比（1..100，默认 15），当 action=up 或 down 时使用"},
					},
					Required: []string{"action"},
				},
			},
			run: c.toolSetVolume,
		},
		{
			decl: gemini.FunctionDeclaration{
				Name: "switch_persona",
				Description: "在当前对话中临时切换音箱的说话人设/角色（不会修改默认开机配置，下次重新唤醒或重启后自动恢复为默认的小雅管家）。\n" +
					"【何时必须调用】当用户明确要求音箱切换角色或风格时调用，例如：「切换成英语外教」「用英语外教和我练口语」「变成故事姐姐讲故事」「切换成百科老师」「当我的幽默搭子」「切换回小雅」「变回原来的小雅管家」。\n" +
					"【何时不要调用】用户只是在闲聊中提到老师、故事等词，并没有让你切换人设时不要调用。\n" +
					"【调用方式】在 persona 中填写目标角色名称或 ID（内置：小雅管家/xiaoya、百科老师/teacher、幽默搭子/comedian、英语外教/english、故事姐姐/storyteller；也可以是用户指定的其他角色名）。",
				Parameters: &gemini.Schema{
					Type: "OBJECT",
					Properties: map[string]*gemini.Schema{
						"persona": {Type: "STRING", Description: "目标人设名称或 ID（如：英语外教、故事姐姐、百科老师、幽默搭子、小雅管家）"},
					},
					Required: []string{"persona"},
				},
			},
			run: c.toolSwitchPersona,
		},
		{
			decl: gemini.FunctionDeclaration{
				Name: "get_weather",
				Description: "查询指定城市或设备当前所在地的实时天气与未来三天天气预报。\n" +
					"【何时必须调用】当用户询问天气、气温、降水、穿衣建议或未来几天天气预报时必须调用。\n" +
					"【何时不要调用】用户只是在闲聊或故事中提及天气词语，而非查询天气时不要调用。\n" +
					"【调用方式】在 location 中只填写纯城市名（例如 Folsom、北京、Tokyo），不要附加国家、州、省等限定词——不要写成“美国加州 Folsom”这类短语；用户未指定城市时必须留空，自动使用默认所在地；在 day 中填 today、tomorrow 或 forecast。",
				Parameters: &gemini.Schema{
					Type: "OBJECT",
					Properties: map[string]*gemini.Schema{
						"location": {Type: "STRING", Description: "纯城市名，如 Folsom 或北京；不要带国家/州省前缀；留空则查询默认所在地"},
						"day":      {Type: "STRING", Description: "查询时段：today（今天）、tomorrow（明天）或 forecast（未来三天）"},
					},
				},
			},
			run: c.toolGetWeather,
		},
		{
			decl: gemini.FunctionDeclaration{
				Name: "get_stock_quote",
				Description: "查询美股实时股价：现价、今日涨跌、今日最高/最低。数据来自专业行情源（Yahoo Finance / Nasdaq 双源），是精确数字。\n" +
					"【何时必须调用】当用户询问某只股票现在多少钱、涨了还是跌了、行情如何时必须调用。股价是实时数据，禁止凭记忆回答，也禁止用 web_search 的搜索摘要凑数。\n" +
					"【何时不要调用】用户只是闲聊中提到股票或公司、讨论投资观点或历史走势时不要调用；询问大盘指数、基金净值或非美股时改用 web_search。\n" +
					"【调用方式】symbol 只填美股代码（大写字母），把公司名换成代码：英特尔 INTC、英伟达 NVDA、苹果 AAPL、微软 MSFT、特斯拉 TSLA、谷歌 GOOGL、亚马逊 AMZN、Meta META、AMD 就填 AMD。不确定代码的冷门公司先用 web_search 确认代码，不要乱猜。",
				Parameters: &gemini.Schema{
					Type: "OBJECT",
					Properties: map[string]*gemini.Schema{
						"symbol": {Type: "STRING", Description: "美股代码，如 INTC、NVDA、AAPL"},
					},
					Required: []string{"symbol"},
				},
			},
			run: c.toolGetStockQuote,
		},
		{
			decl: gemini.FunctionDeclaration{
				Name: "convert_units",
				Description: "精确换算单位：重量、体积、长度、面积、速度、气压、温度，英制与公制、中国常用单位（斤、两）互换。本工具本地精确计算。\n" +
					"【何时必须调用】当用户问任何单位换算时必须调用，禁止心算——尤其盎司、液盎司、华氏度、psi、平方英尺这类最容易搞错的。\n" +
					"【何时不要调用】用户只是提到带单位的数值但不需要换算（如复述胎压数值、聊食谱用量）时不要调用。\n" +
					"【调用方式】value 填数值，from_unit、to_unit 填单位（用户说的原样即可：oz、盎司、fl oz、液盎司、华氏度、摄氏度、psi、bar、平方米、平方英尺、斤、磅、英里、公里都认识）。注意 oz 是重量盎司，fl oz / 液盎司才是液体体积，不要填混。",
				Parameters: &gemini.Schema{
					Type: "OBJECT",
					Properties: map[string]*gemini.Schema{
						"value":     {Type: "NUMBER", Description: "要换算的数值"},
						"from_unit": {Type: "STRING", Description: "原单位，如 oz、华氏度、psi"},
						"to_unit":   {Type: "STRING", Description: "目标单位，如 g、摄氏度、bar"},
					},
					Required: []string{"value", "from_unit", "to_unit"},
				},
			},
			run: c.toolConvertUnits,
		},
		{
			decl: gemini.FunctionDeclaration{
				Name: "get_exchange_rate",
				Description: "查询两种货币之间的汇率，并可换算具体金额。数据来自欧洲央行参考汇率等双源，是当天参考汇率。\n" +
					"【何时必须调用】当用户问汇率、换汇、某个金额折合另一种货币是多少时必须调用。汇率每天变化，禁止凭记忆回答。\n" +
					"【何时不要调用】用户只是提到价格或金额、没有要查汇率或换算货币时不要调用。\n" +
					"【调用方式】from_currency、to_currency 填三字母代码：美元 USD、人民币 CNY、日元 JPY、欧元 EUR、英镑 GBP、港币 HKD、新台币 TWD、加元 CAD、澳元 AUD、韩元 KRW。amount 填要换算的金额，用户没提金额就不填（按 1 算）；用户没说哪两种货币时默认 from=USD、to=CNY。",
				Parameters: &gemini.Schema{
					Type: "OBJECT",
					Properties: map[string]*gemini.Schema{
						"from_currency": {Type: "STRING", Description: "源币种三字母代码，如 USD"},
						"to_currency":   {Type: "STRING", Description: "目标币种三字母代码，如 CNY"},
						"amount":        {Type: "NUMBER", Description: "要换算的金额，可选，默认 1"},
					},
				},
			},
			run: c.toolGetExchangeRate,
		},
		{
			decl: gemini.FunctionDeclaration{
				Name: "get_air_quality",
				Description: "查询某地当前空气质量：美国 AQI 指数、等级与 PM2.5 / PM10。\n" +
					"【何时必须调用】当用户问空气质量、AQI、PM2.5、雾霾，或问能不能开窗、能不能户外跑步运动（与空气相关时）必须调用。\n" +
					"【何时不要调用】用户问的是温度、下雨等天气本身时用 get_weather；只是闲聊提到空气时不要调用。\n" +
					"【调用方式】location 只填写纯城市名（不要加国家、州省前缀）；用户未指定城市时留空，自动使用默认所在地。",
				Parameters: &gemini.Schema{
					Type: "OBJECT",
					Properties: map[string]*gemini.Schema{
						"location": {Type: "STRING", Description: "纯城市名，如 Folsom 或北京；留空则查询默认所在地"},
					},
				},
			},
			run: c.toolGetAirQuality,
		},
		{
			decl: gemini.FunctionDeclaration{
				Name: "web_search",
				Description: "联网搜索实时网页信息与新闻资讯。\n" +
					"【何时必须调用】仅当用户明确询问需要外部实时信息、最新动态、新闻，或具体可查证的事实时才调用（查天气优先使用 get_weather）。\n" +
					"【何时不要调用】闲聊、生活建议、观点讨论、已知常识、安慰陪聊时绝对不要调用，直接凭自身知识自然回答；已有专门工具可处理时也不要调用。\n" +
					"【调用方式】在 query 中提炼简洁精准的搜索关键词（英文主题优先用英文关键词，中文主题用中文关键词）；在 category 中选择频道：查询新闻报道与近期热点填 \"news\"，其余通用网页与具体事实查询填 \"general\"。时效要求用 time_range 表达：问今天、最新的填 \"day\"，问最近一周的填 \"week\"；不要把具体日期（如 2026-12-09）写进 query，那会干扰搜索引擎匹配。",
				Parameters: &gemini.Schema{
					Type: "OBJECT",
					Properties: map[string]*gemini.Schema{
						"query":      {Type: "STRING", Description: "精准搜索关键词"},
						"category":   {Type: "STRING", Description: "搜索频道：general（默认，通用网页查询）或 news（新闻与热点资讯）"},
						"time_range": {Type: "STRING", Description: "时效范围，可选：day（今天/最新）、week、month、year；无时效要求时不填"},
					},
					Required: []string{"query"},
				},
			},
			run: c.toolWebSearch,
		},
		{
			decl: gemini.FunctionDeclaration{
				Name: "control_music",
				Description: "控制汽水音乐播放（推荐电台、听歌模式、搜索点歌、暂停、继续、切歌、停止）。\n" +
					"【何时必须调用】当用户要求放歌、听音乐、点播指定歌曲或歌手、开启或切换某种听歌模式（如专注、助眠、摸鱼、深夜EMO、DJ、个性推荐等）、查询支持哪些听歌模式，或要求暂停、继续、停止、下一首、上一首时必须调用。\n" +
					"【何时不要调用】用户只是在聊天中提到歌名或歌手，并没有要求播放或控制音乐时不要调用。\n" +
					"【调用方式】在 action 中填写动作：\n" +
					"- play：当用户只说了“播放音乐/放首歌/听歌”而没有指定具体歌名或歌手时，不要填 query（留空即可，音箱会自动播放每日刷新的个性推荐电台）；当用户指定了具体歌名、歌手或曲风点播（如“放点周杰伦的歌”）时填进 query；若明确要求只播这一首、播完自动停止则将 single 设为 true，否则默认 false 连续播放；\n" +
					"- play_mode：开启或切换听歌模式/场景电台，把模式名称写进 mode。用户不需要说出“模式”二字——当用户陈述自己正在做的事或所处场景（洗澡、跑步、开车、做饭、学习、睡前、通勤等），且可用模式中存在同名或对应的模式时，这就是在选模式，必须用 play_mode，绝不能把场景词（如“洗澡”）当作 query 去搜索同名歌曲；\n" +
					"- modes：查询当前支持哪些听歌模式；\n" +
					"- pause / resume / stop / next / prev：暂停、继续、停止、下一首、上一首。\n" +
					"【调用后必须播报】工具返回后必须先用语音简短确认结果（例如「好，正在播放个性推荐」），绝不能沉默直接结束；确认说完对话会自动结束，不要再调用 end_conversation。",
				Parameters: &gemini.Schema{
					Type: "OBJECT",
					Properties: map[string]*gemini.Schema{
						"action": {Type: "STRING", Description: "音乐控制动作：play、play_mode、modes、pause、resume、stop、next、prev"},
						"query":  {Type: "STRING", Description: "仅当用户指定了具体歌名、歌手或风格时填写；笼统说“播放音乐/放首歌”请留空"},
						"mode":   {Type: "STRING", Description: "当 action=play_mode 时要开启的听歌模式名称，以系统提示中给出的当前可用模式为准（如 专注模式、助眠模式、深夜EMO、个性推荐）"},
						"single": {Type: "BOOLEAN", Description: "仅在 action=play 且指定了歌曲时生效：明确只要这一首播完自动停止则设为 true；默认 false 连续播放"},
					},
					Required: []string{"action"},
				},
			},
			run: c.toolControlMusic,
		},
		{
			decl: gemini.FunctionDeclaration{
				Name: "manage_task",
				Description: "管理音箱的定时任务，统一支持闹钟、倒计时、事件提醒、定时放歌以及定时 AI 任务。\n" +
					"【何时必须调用】当用户要求设闹钟、设倒计时、定时提醒某件事、定时放音乐、查看已有闹钟/任务、取消/删除任务、贪睡延迟响铃、或关闭正在响的闹钟时必须调用。\n" +
					"【何时不要调用】用户只是在聊天中提到时间或闹钟，并没有要求创建、查询或管理任务时不要调用。\n" +
					"【调用方式】action 填 create / list / delete / dismiss / snooze：\n" +
					"- create：按任务意图选 action_type（ring=闹钟响铃、speak=倒计时/事件语音提醒、play_music=定时播放音乐、stop_music=定时静默关闭/暂停音乐、agent=到点执行复杂AI查询/指令），相对时间优先填 delay_seconds（如10分钟后填600），绝对时间填 at（格式 YYYY-MM-DD HH:MM 或 HH:MM），周期任务填 repeat（daily / weekdays / weekends / mon,wed,fri）；title 写简短标题，payload 写具体提醒内容/歌名或听歌模式名/AI指令（play_music 时 payload 优先按听歌模式名解析，如“起床”，无此模式才当歌名搜索）；\n" +
					"- list：列出当前全部任务；\n" +
					"- delete：在 target 中填任务标题关键词、ID 或 all（删除全部）；\n" +
					"- dismiss：立即关闭正在响的闹钟；\n" +
					"- snooze：将正在响的闹钟延迟响铃（delay_seconds 默认 300 秒）。",
				Parameters: &gemini.Schema{
					Type: "OBJECT",
					Properties: map[string]*gemini.Schema{
						"action":        {Type: "STRING", Description: "操作：create、list、delete、dismiss、snooze"},
						"action_type":   {Type: "STRING", Description: "create 时的任务动作类型：ring（闹钟）、speak（提醒/倒计时）、play_music（定时放歌）、stop_music（定时关闭音乐/睡眠定时）、agent（定时AI指令）"},
						"title":         {Type: "STRING", Description: "任务标题"},
						"payload":       {Type: "STRING", Description: "提醒内容、音乐关键词或定时AI指令"},
						"delay_seconds": {Type: "INTEGER", Description: "相对延迟秒数（如 5 分钟填 300）"},
						"at":            {Type: "STRING", Description: "触发本地时间（YYYY-MM-DD HH:MM 或 HH:MM）"},
						"repeat":        {Type: "STRING", Description: "重复周期：空（一次性）、daily、weekdays、weekends 或 mon,wed,fri"},
						"volume":        {Type: "INTEGER", Description: "可选：任务音量百分比 1-100（响铃/播报/放歌的目标音量）；不填或 0 表示默认（放歌渐入到平常音量、响铃播报至少 75%）"},
						"fade_in":       {Type: "BOOLEAN", Description: "可选：音量爬坡渐入——从低音量平滑升到任务音量，而不是一下跳过去（适合起床闹钟/起床音乐）"},
						"fade_from":     {Type: "INTEGER", Description: "可选：爬坡起始音量百分比，默认 10；仅 fade_in 时有意义"},
						"target":        {Type: "STRING", Description: "delete 时的目标任务关键词、ID 或 all"},
					},
					Required: []string{"action"},
				},
			},
			run: c.toolManageTask,
		},
	}
}

// liveTools returns the tools declared to the Live voice model,
// per the configured agent mode.
func (c *Controller) liveTools() []toolDef {
	if c.cfgMgr.Get().Gemini.AgentMode == "direct" {
		return c.actionTools()
	}
	return []toolDef{{decl: delegateDeclaration, run: c.toolDelegate}}
}

// toolDeclarations returns the Live session's declarations, in
// registration order.
func (c *Controller) toolDeclarations() []gemini.FunctionDeclaration {
	defs := c.liveTools()
	out := make([]gemini.FunctionDeclaration, 0, len(defs))
	for _, d := range defs {
		out = append(out, d.decl)
	}
	return out
}

// actionDeclarations returns the action tools' declarations for
// the backend decider.
func (c *Controller) actionDeclarations() []gemini.FunctionDeclaration {
	defs := c.actionTools()
	out := make([]gemini.FunctionDeclaration, 0, len(defs))
	for _, d := range defs {
		out = append(out, d.decl)
	}
	return out
}

// dispatchToolCall is the gemini client's OnToolCall callback.
// gen identifies the session the call arrived on: a call from a
// superseded session is answered with an error and never executed
// against the new session's state.
func (c *Controller) dispatchToolCall(gen uint64, id, name string, args map[string]any) gemini.ToolResult {
	c.mu.Lock()
	if gen != c.sessionGen {
		c.mu.Unlock()
		log.Printf("tool call from superseded session ignored: %s args=%v", name, args)
		return gemini.ToolResult{Response: map[string]any{"error": "session superseded"}}
	}
	c.activeToolCalls++
	c.lastToolCallAt = time.Now()
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.activeToolCalls > 0 {
			c.activeToolCalls--
		}
		c.mu.Unlock()
	}()

	for _, d := range c.liveTools() {
		if d.decl.Name == name {
			display, res := d.run(args)
			log.Printf("tool call: %s args=%v -> %s", name, args, display)
			c.appendToolTranscript(display)
			return res
		}
	}
	log.Printf("tool call: unknown tool %q args=%v", name, args)
	c.appendToolTranscript("未知工具：" + name)
	return gemini.ToolResult{Response: map[string]any{"error": "unknown tool: " + name}}
}

// toolEndConversation implements the "退下" tool: the user dismisses
// the assistant and the session ends itself instead of idling out
// after two minutes. The actual close waits for the model's current
// turn to complete so its farewell is fully spoken
// (onGeminiTurnComplete); a failsafe closes the session anyway if
// the turn never completes. The result is scheduled SILENT: the
// farewell precedes the call in the same turn, and the model must
// not generate a post-tool reply (on native-audio models that
// extra audio generation is also what trips the server's
// CONTENT_TYPE_AUDIO close-1007 quirk).
func (c *Controller) toolEndConversation(args map[string]any) (string, gemini.ToolResult) {
	c.requestSessionEnd()
	c.syncLEDState()
	return "end_conversation · 结束会话", gemini.ToolResult{
		Response:   map[string]any{"result": "会话已结束。"},
		Scheduling: "SILENT",
	}
}

// requestSessionEnd arms the end-of-session close for the
// end_conversation tool: the session closes when the current
// turn completes, or after the failsafe delay. Returns true when
// this call newly armed the close (a session exists and no close
// was already pending).
func (c *Controller) requestSessionEnd() bool {
	return c.armSessionEnd(1*time.Second, 8*time.Second)
}

// requestTaskSessionEnd arms end-of-session close for a one-shot scheduled task
// (speak/agent), giving enough headroom for Gemini to think, run any delegated
// tool calls, and speak the final result before closing.
func (c *Controller) requestTaskSessionEnd() bool {
	return c.armSessionEnd(25*time.Second, 25*time.Second)
}

func (c *Controller) armSessionEnd(minIdle, maxWait time.Duration) bool {
	c.mu.Lock()
	sess := c.session
	already := c.endSessionPending
	if sess != nil {
		c.endSessionPending = true
		c.endSessionAudioSeen = false
	}
	c.mu.Unlock()
	if sess == nil || already {
		return false
	}
	go c.endSessionFailsafe(sess, minIdle, maxWait)
	return true
}

// endSessionFailsafe closes the session if the farewell/task turn does
// not complete promptly. It only ever closes the exact session the
// close was armed in.
func (c *Controller) endSessionFailsafe(sess *gemini.Session, minIdle, maxWait time.Duration) {
	armedAt := time.Now()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		c.mu.Lock()
		cur := c.session
		pending := c.endSessionPending
		st := c.state
		activeTools := c.activeToolCalls
		audioSeen := c.endSessionAudioSeen
		c.mu.Unlock()
		if !pending || sess == nil || cur != sess {
			return
		}
		elapsed := time.Since(armedAt)
		// Early close only once model audio has actually
		// arrived and drained. Before that the model may
		// still be generating its confirmation (observed
		// 2026-12-12 16:41: control_music armed the close,
		// no audio within 1s, failsafe killed the session
		// and the announcement never played). Turn-complete
		// is the normal close path; this is only a failsafe.
		if elapsed >= maxWait || (activeTools == 0 && audioSeen && elapsed >= minIdle && st != StateSpeaking && !c.playback.IsPlaying()) {
			// Same drain handshake as turn-complete close: the
			// IsPlaying heuristic alone cuts the speech tail.
			c.playback.Drain(6 * time.Second)
			// Re-verify session identity after Drain() so we never
			// kill a newer conversation started during the drain window.
			c.mu.Lock()
			stillSame := c.session == sess && c.endSessionPending
			c.mu.Unlock()
			if !stillSame {
				return
			}
			log.Printf("tool end_conversation: closing session (elapsed=%v)", elapsed.Round(time.Millisecond))
			c.StopConversation()
			return
		}
	}
}

func (c *Controller) toolSetVolume(args map[string]any) (string, gemini.ToolResult) {
	c.mu.Lock()
	curRaw := c.volume
	c.mu.Unlock()
	curPct := volumeRawToPct(curRaw)

	action, _ := args["action"].(string)
	action = strings.ToLower(strings.TrimSpace(action))
	if action == "" {
		if _, hasPct := args["percent"]; hasPct {
			action = "set"
		} else {
			action = "up"
		}
	}

	var targetPct int
	switch action {
	case "set":
		targetPct = argInt(args, "percent", curPct)
	case "up":
		step := argInt(args, "step", 15)
		if step < 1 {
			step = 15
		}
		targetPct = curPct + step
	case "down":
		step := argInt(args, "step", 15)
		if step < 1 {
			step = 15
		}
		targetPct = curPct - step
	case "max":
		targetPct = 100
	case "min":
		targetPct = 10
	default:
		return "set_volume · 参数无效", gemini.ToolResult{Response: map[string]any{
			"error": fmt.Sprintf("不支持的音量调节动作 %q", action),
		}}
	}

	if targetPct < 0 {
		targetPct = 0
	} else if targetPct > 100 {
		targetPct = 100
	}
	targetRaw := volumePctToRaw(targetPct)
	appliedRaw, _ := c.SetVolume(targetRaw, true)
	appliedPct := volumeRawToPct(appliedRaw)

	return fmt.Sprintf("set_volume · %d%%", appliedPct), gemini.ToolResult{
		Response: map[string]any{
			"volume_percent":   appliedPct,
			"previous_percent": curPct,
			"message":          fmt.Sprintf("音量已调整为 %d%%", appliedPct),
		},
	}
}

func argInt(args map[string]any, key string, fallback int) int {
	v, ok := args[key]
	if !ok || v == nil {
		return fallback
	}
	switch n := v.(type) {
	case float64:
		return int(n + 0.5)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return fallback
	}
}

func (c *Controller) toolSwitchPersona(args map[string]any) (string, gemini.ToolResult) {
	raw, _ := args["persona"].(string)
	target := strings.TrimSpace(raw)
	if target == "" {
		return "switch_persona · 参数为空", gemini.ToolResult{Response: map[string]any{
			"error": "请说明要切换成哪个人设。",
		}}
	}

	preset, matched := matchBuiltinPersona(target)
	if !matched {
		prompt := fmt.Sprintf("你现在临时切换为「%s」人设，请完全用该角色的语气、身份和风格与用户自然口语对话，每次回复简短适合朗读。", target)
		c.mu.Lock()
		c.activePersonaPrompt = prompt
		c.mu.Unlock()
		return "switch_persona · " + target, gemini.ToolResult{Response: map[string]any{
			"persona":     target,
			"instruction": prompt + "\n请立即用新角色向用户打个简短招呼或直接回应用户的请求。",
		}}
	}

	if preset.ID == "xiaoya" {
		defaultPrompt := c.cfgMgr.Get().Gemini.SystemPrompt
		c.mu.Lock()
		c.activePersonaPrompt = ""
		c.mu.Unlock()
		return "switch_persona · " + preset.Name, gemini.ToolResult{Response: map[string]any{
			"persona":     preset.Name,
			"instruction": "已恢复为默认人设：\n" + defaultPrompt + "\n请立即用小雅管家的口吻简短回应用户。",
		}}
	}

	c.mu.Lock()
	c.activePersonaPrompt = preset.SystemPrompt
	c.mu.Unlock()
	return "switch_persona · " + preset.Name, gemini.ToolResult{Response: map[string]any{
		"persona":     preset.Name,
		"instruction": "已切换到「" + preset.Name + "」人设，请从现在起完全按以下人设与用户对话：\n" + preset.SystemPrompt + "\n请立即用新角色向用户简短打招呼或直接回应。",
	}}
}

func matchBuiltinPersona(query string) (config.Preset, bool) {
	q := strings.ToLower(strings.TrimSpace(query))
	presets := config.BuiltInPresets()
	for _, p := range presets {
		if q == strings.ToLower(p.ID) || strings.Contains(q, strings.ToLower(p.Name)) {
			return p, true
		}
	}
	// Ordered keyword rules: the first keyword contained in the
	// query wins. A map would make a query hitting several
	// keywords (e.g. "幽默老师") resolve nondeterministically.
	keywordRules := []struct{ keyword, presetID string }{
		{"小雅", "xiaoya"},
		{"晓雅", "xiaoya"},
		{"管家", "xiaoya"},
		{"默认", "xiaoya"},
		{"百科", "teacher"},
		{"老师", "teacher"},
		{"幽默", "comedian"},
		{"搭子", "comedian"},
		{"英语", "english"},
		{"外教", "english"},
		{"故事", "storyteller"},
		{"姐姐", "storyteller"},
	}
	for _, rule := range keywordRules {
		if strings.Contains(q, rule.keyword) {
			for _, p := range presets {
				if p.ID == rule.presetID {
					return p, true
				}
			}
		}
	}
	return config.Preset{}, false
}

func (c *Controller) resetOutboundClients() {
	c.clientsMu.Lock()
	c.weatherClient = nil
	c.searchClient = nil
	c.deciderClient = nil
	c.stockClient = nil
	c.forexClient = nil
	c.aqClient = nil
	c.clientsMu.Unlock()
}

func (c *Controller) getForexClient() (*forex.Client, error) {
	c.clientsMu.Lock()
	defer c.clientsMu.Unlock()
	if c.forexClient != nil {
		return c.forexClient, nil
	}
	cl, err := forex.NewClient(c.cfgMgr.Get().Gemini.ProxyURL)
	if err != nil {
		return nil, err
	}
	c.forexClient = cl
	return cl, nil
}

func (c *Controller) getAQClient() (*airquality.Client, error) {
	c.clientsMu.Lock()
	defer c.clientsMu.Unlock()
	if c.aqClient != nil {
		return c.aqClient, nil
	}
	cl, err := airquality.NewClient(c.cfgMgr.Get().Gemini.ProxyURL)
	if err != nil {
		return nil, err
	}
	c.aqClient = cl
	return cl, nil
}

func (c *Controller) toolGetExchangeRate(args map[string]any) (string, gemini.ToolResult) {
	from := strings.ToUpper(strings.TrimSpace(strArg(args, "from_currency")))
	to := strings.ToUpper(strings.TrimSpace(strArg(args, "to_currency")))
	if from == "" {
		from = "USD"
	}
	if to == "" {
		to = "CNY"
	}
	amount := 1.0
	if v, ok := args["amount"].(float64); ok && v > 0 {
		amount = v
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	client, err := c.getForexClient()
	if err != nil {
		log.Printf("tool get_exchange_rate client init failed: %v", err)
		return "get_exchange_rate · 配置错误", gemini.ToolResult{Response: map[string]any{
			"error": "网络代理配置无效，请检查后台设置。",
		}}
	}
	r, err := client.Fetch(ctx, from, to)
	if err != nil {
		log.Printf("tool get_exchange_rate(%s->%s) failed: %v", from, to, err)
		return "get_exchange_rate · 查询失败", gemini.ToolResult{Response: map[string]any{
			"error": "暂时查不到汇率，请向用户致歉。",
		}}
	}
	summary := fmt.Sprintf("汇率：1 %s = %s %s", from, unitconv.Format(r.Rate), to)
	if amount != 1 {
		summary += fmt.Sprintf("；%s %s = %s %s", unitconv.Format(amount), from, unitconv.Format(amount*r.Rate), to)
	}
	if r.Date != "" {
		summary += fmt.Sprintf("（%s，来源 %s）", r.Date, r.Source)
	}
	return fmt.Sprintf("get_exchange_rate · %s→%s %s", from, to, unitconv.Format(r.Rate)), gemini.ToolResult{Response: map[string]any{
		"rate":    r,
		"summary": summary,
	}}
}

func (c *Controller) toolGetAirQuality(args map[string]any) (string, gemini.ToolResult) {
	loc, _ := args["location"].(string)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	client, err := c.getAQClient()
	if err != nil {
		log.Printf("tool get_air_quality client init failed: %v", err)
		return "get_air_quality · 配置错误", gemini.ToolResult{Response: map[string]any{
			"error": "网络代理配置无效，请检查后台设置。",
		}}
	}
	rep, err := client.Fetch(ctx, loc)
	if err != nil {
		log.Printf("tool get_air_quality(%q) failed: %v", loc, err)
		return "get_air_quality · 查询失败", gemini.ToolResult{Response: map[string]any{
			"error": "暂时查不到空气质量，请向用户致歉。",
		}}
	}
	summary := fmt.Sprintf("%s 当前空气质量 AQI %d（%s），PM2.5 %.0f 微克每立方米，PM10 %.0f。（来源 %s）",
		rep.Location, rep.USAQI, rep.Category, rep.PM25, rep.PM10, rep.Source)
	return fmt.Sprintf("get_air_quality · %s AQI %d %s", rep.Location, rep.USAQI, rep.Category), gemini.ToolResult{Response: map[string]any{
		"report":  rep,
		"summary": summary,
	}}
}

func (c *Controller) getStockClient() (*stockquote.Client, error) {
	c.clientsMu.Lock()
	defer c.clientsMu.Unlock()
	if c.stockClient != nil {
		return c.stockClient, nil
	}
	cl, err := stockquote.NewClient(c.cfgMgr.Get().Gemini.ProxyURL)
	if err != nil {
		return nil, err
	}
	c.stockClient = cl
	return cl, nil
}

func (c *Controller) toolGetStockQuote(args map[string]any) (string, gemini.ToolResult) {
	sym, _ := args["symbol"].(string)
	sym = strings.TrimSpace(sym)
	if sym == "" {
		return "get_stock_quote · 代码为空", gemini.ToolResult{Response: map[string]any{
			"error": "股票代码不能为空。",
		}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	client, err := c.getStockClient()
	if err != nil {
		log.Printf("tool get_stock_quote client init failed: %v", err)
		return "get_stock_quote · 配置错误", gemini.ToolResult{Response: map[string]any{
			"error": "网络代理配置无效，请检查后台设置。",
		}}
	}
	q, err := client.Fetch(ctx, sym)
	if err != nil {
		log.Printf("tool get_stock_quote(%q) failed: %v", sym, err)
		return "get_stock_quote · 查询失败", gemini.ToolResult{Response: map[string]any{
			"error": "暂时查不到这只股票的行情，请向用户致歉。",
		}}
	}
	name := q.Name
	if name == "" {
		name = q.Symbol
	}
	summary := fmt.Sprintf("%s（%s）现价 %.2f 美元", name, q.Symbol, q.Price)
	if q.HasChange {
		dir := "涨"
		if q.Change < 0 {
			dir = "跌"
		}
		summary += fmt.Sprintf("，今%s %.2f（%+.2f%%）", dir, math.Abs(q.Change), q.ChangePct)
	}
	if q.DayHigh > 0 && q.DayLow > 0 {
		summary += fmt.Sprintf("，今日高 %.2f、低 %.2f", q.DayHigh, q.DayLow)
	}
	if q.AsOf != "" {
		summary += fmt.Sprintf("。数据时间 %s（来源 %s）", q.AsOf, q.Source)
	} else {
		summary += fmt.Sprintf("。（来源 %s）", q.Source)
	}
	label := fmt.Sprintf("get_stock_quote · %s %.2f", q.Symbol, q.Price)
	if q.HasChange {
		label += fmt.Sprintf(" (%+.2f%%)", q.ChangePct)
	}
	return label, gemini.ToolResult{Response: map[string]any{
		"quote":   q,
		"summary": summary,
	}}
}

func (c *Controller) toolConvertUnits(args map[string]any) (string, gemini.ToolResult) {
	value := 1.0
	if v, ok := args["value"].(float64); ok {
		value = v
	}
	from, _ := args["from_unit"].(string)
	to, _ := args["to_unit"].(string)
	result, err := unitconv.Convert(value, from, to)
	if err != nil {
		return "convert_units · 换算失败", gemini.ToolResult{Response: map[string]any{
			"error": err.Error() + "。请向用户说明并请他确认单位。",
		}}
	}
	summary := fmt.Sprintf("%s %s ≈ %s %s", unitconv.Format(value), strings.TrimSpace(from), unitconv.Format(result), strings.TrimSpace(to))
	return "convert_units · " + summary, gemini.ToolResult{Response: map[string]any{
		"result":  result,
		"summary": summary,
	}}
}

func (c *Controller) getWeatherClient() (*weather.Client, error) {
	c.clientsMu.Lock()
	defer c.clientsMu.Unlock()
	if c.weatherClient != nil {
		return c.weatherClient, nil
	}
	cl, err := weather.NewClient(c.cfgMgr.Get().Gemini.ProxyURL)
	if err != nil {
		return nil, err
	}
	c.weatherClient = cl
	return cl, nil
}

func (c *Controller) getSearchClient() (*search.Client, error) {
	c.clientsMu.Lock()
	defer c.clientsMu.Unlock()
	if c.searchClient != nil {
		return c.searchClient, nil
	}
	cfg := c.cfgMgr.Get().Gemini
	cl, err := search.NewClient(cfg.SearchURL, cfg.ProxyURL)
	if err != nil {
		return nil, err
	}
	c.searchClient = cl
	return cl, nil
}

func (c *Controller) toolGetWeather(args map[string]any) (string, gemini.ToolResult) {
	loc, _ := args["location"].(string)
	day, _ := args["day"].(string)
	day = strings.ToLower(strings.TrimSpace(day))

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	client, err := c.getWeatherClient()
	if err != nil {
		log.Printf("tool get_weather client init failed: %v", err)
		return "get_weather · 配置错误", gemini.ToolResult{Response: map[string]any{
			"error": "网络代理配置无效，请检查后台设置。",
		}}
	}
	rep, err := client.Fetch(ctx, loc)
	if err != nil {
		log.Printf("tool get_weather(%q) failed: %v", loc, err)
		return "get_weather · 查询失败", gemini.ToolResult{Response: map[string]any{
			"error": "暂时查不到天气信息，请向用户致歉。",
		}}
	}

	summary := fmt.Sprintf("%s 当前%s，%d°C（华氏%d度），湿度%d%%。",
		rep.Location, rep.Condition, rep.TempC, rep.TempF, rep.HumidityPct)
	if len(rep.Days) > 0 {
		t := rep.Days[0]
		summary += fmt.Sprintf(" 今天最高%d°C（%d°F），最低%d°C（%d°F），降水概率%d%%。",
			t.TempMaxC, t.TempMaxF, t.TempMinC, t.TempMinF, t.PrecipProbMax)
	}
	if (day == "tomorrow" || day == "forecast") && len(rep.Days) > 1 {
		tm := rep.Days[1]
		summary += fmt.Sprintf(" 明天%s，%d到%d°C（%d到%d°F），降水概率%d%%。",
			tm.Condition, tm.TempMinC, tm.TempMaxC, tm.TempMinF, tm.TempMaxF, tm.PrecipProbMax)
	}
	if day == "forecast" && len(rep.Days) > 2 {
		d2 := rep.Days[2]
		summary += fmt.Sprintf(" 后天%s，%d到%d°C。", d2.Condition, d2.TempMinC, d2.TempMaxC)
	}

	return fmt.Sprintf("get_weather · %s %d°C %s", rep.Location, rep.TempC, rep.Condition), gemini.ToolResult{
		Response: map[string]any{
			"report":  rep,
			"summary": summary,
		},
	}
}

func (c *Controller) toolWebSearch(args map[string]any) (string, gemini.ToolResult) {
	query, _ := args["query"].(string)
	query = strings.TrimSpace(query)
	category, _ := args["category"].(string)
	category = strings.ToLower(strings.TrimSpace(category))
	if query == "" {
		return "web_search · 关键词为空", gemini.ToolResult{Response: map[string]any{
			"error": "搜索关键词不能为空。",
		}}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	client, err := c.getSearchClient()
	if err != nil {
		log.Printf("tool web_search client init failed: %v", err)
		return "web_search · 配置错误", gemini.ToolResult{Response: map[string]any{
			"error": "网络代理配置无效，请检查后台设置。",
		}}
	}
	timeRange, _ := args["time_range"].(string)
	results, err := client.Search(ctx, query, category, 6, timeRange)
	if err != nil {
		log.Printf("tool web_search(%q, %q) failed: %v", query, category, err)
		return "web_search · 搜索失败", gemini.ToolResult{Response: map[string]any{
			"error": "联网搜索暂时不可用。不要向用户道歉或说无法提供建议：若问题不依赖实时信息，直接凭自身知识自然回答；只有必须实时数据时才简短说明查不到。",
		}}
	}
	if len(results) == 0 {
		return fmt.Sprintf("web_search · %s（无结果）", query), gemini.ToolResult{Response: map[string]any{
			"query":   query,
			"results": []any{},
			"summary": "没有搜到直接匹配的网页结果。",
		}}
	}

	var b strings.Builder
	for i, r := range results {
		if r.Published != "" {
			fmt.Fprintf(&b, "%d. [%s] %s：%s\n", i+1, r.Published, r.Title, r.Snippet)
		} else {
			fmt.Fprintf(&b, "%d. %s：%s\n", i+1, r.Title, r.Snippet)
		}
		if r.Excerpt != "" {
			fmt.Fprintf(&b, "正文摘录：%s\n", r.Excerpt)
		}
	}
	label := fmt.Sprintf("web_search · %s（%d条）", query, len(results))
	resp := map[string]any{
		"query":   query,
		"results": results,
		"summary": strings.TrimSpace(b.String()),
	}
	if category == "news" {
		label = fmt.Sprintf("web_search(news) · %s（%d条）", query, len(results))
		resp["note"] = "播报要求：按日期从新到旧播报最相关的几条，并带上每条的发布日期；如果结果里没有今天发布的新闻，先明确告诉用户今天暂无新消息，再播报最近日期的几条——不要说「没有查询到」，那会让用户以为搜索失败。"
	}
	return label, gemini.ToolResult{Response: resp}
}
