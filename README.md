# web2api — 多引擎号池管理网关（Go）

> 📚 **在线文档**：[项目介绍与 v1 API 文档](https://plunjoin.github.io/web2api/)

`docs/` 文档站点使用 [VitePress](https://vitepress.dev/) 构建（只有文档站需要 Node，与 `web/` 前端构建无关），推送 `main` 分支后由 GitHub Pages 自动部署。想在本地预览：

```bash
cd docs
npm ci
npm run dev
```

**号池管理平台**（账号池 → Key 分发 → 调度 → 用量统计），对外输出统一
OpenAI 兼容 API。路由只有一条原则——**谁声明谁接**：模型出现在哪个账号的目录里，
请求就交给那个引擎；没有任何账号声明，直接返回 `404 model_not_found`
（错误里写明当前号池缺哪个模型）。不猜、不兜底、不跨引擎乱试。
详见[号池调度](#号池调度)。

- **Gemini Web（gemini.google.com 网页号）**：`gemini.google.com` 网页版纯 Go 原生逆向
  （Cookie 会话 + `__Secure-1PSIDTS` 自动轮换续命）
- **AI Studio（aistudio.google.com 号）**：`aistudio.google.com` 纯 Go 原生逆向
  ——私有协议 + **WAA（BotGuard）纯 Go VM**（内嵌 goja JS 引擎执行官方解释器
  生成 proof，零浏览器依赖）。native 模式会把上游返回的 inline data 转成 data URI
  随 chat 响应带回，图片/音频类输出不需要额外端点；upstream 模式与第三方 Key 只能出文本
- **订阅引擎（GPT / WorkBuddy / Cursor）**：把订阅制 AI 编程工具的
  账号接入同一号池，每个引擎独立账号池与凭据管理：
  - **GPT（codex）**：OpenAI ChatGPT 订阅号（OAuth 授权或 `~/.codex/auth.json` 导入，
    Responses 协议，gpt-5.x / gpt-6 系列）
  - **WorkBuddy**：腾讯 WorkBuddy SaaS 号，国服（copilot.tencent.com）与国际服
    （www.workbuddy.ai）两个发行版同池混跑（管理台选发行版后扫码授权，或粘贴
    accessToken，OpenAI 协议透传）。额度按套餐/赠送/总计三窗口从上游实时读取，
    只有「总计」用尽才停号；路由优先花掉积分最快作废的账号，遇额度用尽 / 风控 /
    token 失效自动换号，全部不可用时该模型自然落到其它声明同名模型的引擎
  - **Cursor**：Cursor 订阅号。管理台粘贴 access token 或用户 API key
    （API key 首次使用时兑换成 token，只留在内存），走 agent API 直连。
    思考内容从 `reasoning_content` 返回
- **Flow（flow）**：`flow.google.com` 图片 / 视频生成。空闲账号默认每 25 分钟访问项目页续期 Cookie 并写回（`engines.flow.refresh_seconds`，可改为 20–30 分钟）；失败只记状态，不要用管理台「立即检查」代替续期。
- **Flow Music（flowmusic）**：www.flowmusic.app 网页号（Lyria 3.5 / Lyria 3 Pro），
  `POST /v1/music/generations` 原生生成歌曲，**每次返回 A/B 两个版本**；支持纯音乐/歌词、
  时长、BPM、seed。导入 `sb-sb-auth-token` Cookie 或 refresh_token，轮换后的 token 自动写回。
  空闲账号默认每 25 分钟续期会话（`engines.flowmusic.refresh_seconds`）；access_token 仍充足时不会额外轮换。
  anon apikey 需自行从浏览器请求头抓取（不入库到仓库），详见
  [Flow Music 音乐生成](docs/api/flowmusic.md)
- **第三方 Key（custom）**：管理台填 OpenAI 兼容的 Base URL + API Key
  （可点「获取模型列表」），多 Key 轮询。**只承接目录里明确声明了该模型的请求**：
  没有账号声明就 `404 model_not_found`，没拉到模型目录的账号也不再对任意模型开放
  （需在管理台拉目录或手填 `models`）。客户端仍用网关 `sk-` Key 调
  `/v1/chat/completions`。余额查询对齐官方供应商 + OpenAI 兼容中转级联探测
  （`/v1/usage` → `/user/balance` → NewAPI `/api/user/self`）；管理台展示剩余额度，
  约每 10 分钟自动刷新，点「立即检查」也会刷新

**端点按模型用途分流**（`kind` 优先取上游目录的能力标记，其次按模型名推断）：
对话走 `/v1/chat/completions`，视频走 `/v1/videos`，音乐走 `/v1/music/generations`，
图片/语音/向量走 `/v1/images|audio|embeddings` 透传。音乐/图片/语音的透传端点由上游实现，
账号上游不提供该路径时会原样返回上游的 404。音乐和视频模型误发到 chat 端点、
又没有能出媒体的引擎接单时，返回 `400 unsupported_endpoint` 并提示正确入口。

**音乐生成统一规范**：`POST /v1/music/generations`（别名 `POST /v1/audio/generations`）
是唯一的音乐生成入口，所有供应商——Flow Music、AI Studio 原生、AI Studio upstream、
第三方 OpenAI 兼容上游——共用同一套请求字段（`prompt` / `lyrics` / `instrumental` /
`duration` / `bpm` / `seed` / `title` / `ghostwriter` / `response_format`）与同一套响应结构
（`data[]` + `music` 元信息），详见[音乐生成（统一规范）](docs/api/music.md)。

只讲 Responses 协议的客户端（如 Codex）可以直连 `POST /v1/responses`：网关把
`input` / `instructions` / `tools` 转成内部 Chat 请求执行，流式返回
`response.created` / `output_text.delta` / `response.completed` 事件并带 usage。

function calling 在 chat 与 responses 两个端点都可用：`tools` 与 `tool_choice` 会
下发给支持工具调用的上游（custom / AI Studio / GPT），模型发起的调用以
`delta.tool_calls`（chat）或 `function_call` 输出项（responses）返回，历史
`function_call` / `function_call_output` 也会还原成 `assistant.tool_calls` 与
`role=tool` 消息。Gemini Web 逆向、WorkBuddy 这类没有函数调用
通道的上游会忽略 `tools`，仍以纯文本回答；非 function 类型的内置工具
（`local_shell`、`web_search`）由客户端自行执行，网关不下发。

```
                  浏览器打开 http://localhost:8800/admin
                          │ 管理台（邮箱密码登录 → JWT）
                          ▼
              ┌─────── 号池管理平台 ───────┐
              │  号池：加号/删号/启停/检测    │  ← SQLite 持久化
              │  Key：创建/启停/删除         │
              │  用户：注册/余额/兑换码/流水  │
              │  用量：按 Key/引擎/模型 统计  │
              └────────────┬──────────────┘
                           │ 调度（轮询/粘性/冷却/双额度通道）
客户端 ── /v1 ──────────────▼
(Base URL + sk-xxx)   web2api.exe 单二进制
                          ├── Gemini Web：gemini.google.com（Cookie 号池）
                          ├── AI Studio：aistudio.google.com（WAA 号池）
                          ├── 订阅引擎：GPT / WorkBuddy / Cursor
                          ├── Flow Music：flowmusic.app（Lyria 音乐，A/B 两首）
                          └── 第三方 Key：custom（base_url + api_key）
```

## 启动

```powershell
cd web2api   # 进入仓库根目录（按实际克隆路径调整）
# 1. 启动 Redis，按需编辑 config.yaml（监听地址、引擎等）
# 2. 直接运行源码（main.go 位于根目录）
go run . -config config.yaml
#    或先编译再运行（Windows）
go build -o web2api.exe .
.\web2api.exe -config config.yaml
#    Linux/macOS 输出文件名可用 web2api
# go build -o web2api .
# ./web2api -config config.yaml
#    已有 web2api.exe 时也可以双击 deploy\start.bat
# 3. 打开管理台
#    http://localhost:8800/admin   （首次设置邮箱、密码、昵称及 Redis 连接，之后邮箱密码登录）
#    用户控制台在 http://localhost:8800/console（登录页 /login，开放注册后可用 /register）
```

## 管理台与用户控制台

前端是 React + shadcn/ui 单页应用（深色、紧凑的 Linear 风格，中文界面），与网关打包在同一个二进制里：
`/admin` 管理台、`/console` 用户控制台、`/login` 与 `/register` 共用一个页面入口。

| 管理台页面 | 能力 |
|---|---|
| 概览 | 上游账号可用数、24h 请求与消耗金额、用户数与活跃度、用户余额合计、30 天充值/消耗、未使用兑换码、14 天趋势、模型与 Key 消耗排行 |
| 用户 | 搜索/筛选、点击查看详情（Key、最近流水、7 天用量）、新建用户、调整余额（必填备注）、修改角色与用户倍率、重置密码、停用、删除 |
| 兑换码 | 批量生成（面值/数量/批次/有效期/备注）、生成后一键复制或下载 CSV、按状态/批次筛选与导出、停用/整批停用/删除未使用的码、查看兑换人 |
| 余额流水 | 全部用户的余额变动（变动前后余额），按用户/类型/时间/关键词筛选，入账与出账合计 |
| 号池账号 | **运行时加号/删号/启停（不重启即生效）**：Gemini 号填 Cookie；AI Studio 粘贴 `storage-state.json`；订阅引擎 OAuth/粘贴 token；**第三方 Key** 填 Base URL + API Key；实时状态与健康检测 |
| API 密钥 | 管理员 Key 与用户 Key，**金额额度、Key 倍率、过期时间、模型白名单、每分钟请求上限**、清零已用额度、重新生成 |
| 用量 | 按 Key × 模型汇总、趋势图（费用/总 Token/请求）、逐请求明细与扣费计算过程、对用户请求退款、CSV 导出 |
| 计费 | 按模型设置人民币单价（元 / 百万 Token，输入/输出/缓存分别定价），默认单价与实时汇率参考 |
| 模型与定价 | 模型目录、默认倍率 `*`、逐模型倍率行内编辑与恢复默认；**按引擎分组折叠**展示，勾选或整组**批量上下架**（含「全部开放/全部下架」一键操作，不可用时下游 `/v1/models` 不可见）；**模型检查**与上下架 |
| 设置 | 开放注册、注册赠送（元）、新用户默认倍率、每人 Key 上限、视频每秒费用（元）、美元参考汇率、不计量接口开关、站点名、Logo 与公告、版本与一键升级 |
| 审计日志 | 管理员/用户关键操作的不可变留痕（登录、改余额、删账号、Key 变更、改设置等），按时间/操作人/动作/结果/关键词筛选，详情含来源 IP 与失败原因 |
| 接口文档 | 网关 API 与管理 API 的 OpenAPI 3.1 浏览、搜索与导出 |

| 用户控制台页面 | 能力 |
|---|---|
| 概览 | 余额、今日/7 天消耗、14 天趋势、模型分布、最近请求、接入示例、公告 |
| API 密钥 | 创建（可设额度上限）、复制、改名、停用、重新生成、删除 |
| 用量明细 / 账单 | 每次请求的 Token、缓存命中与人民币费用；余额流水（充值、扣费、退款、调整） |
| 兑换充值 | 输入兑换码即时到账，查看兑换记录 |
| 模型与价格 / 账号设置 | 可用模型与对自己生效的倍率；昵称与密码 |

全局 <kbd>Ctrl</kbd>/<kbd>⌘</kbd>+<kbd>K</kbd> 打开命令面板（跳转页面、新建用户/Key/兑换码），表格行可点击查看详情，行尾菜单收纳所有操作，危险操作有确认弹窗。
用户、余额、兑换码的完整说明见 [docs/guide/platform.md](docs/guide/platform.md)。

供应商账号页采用服务卡片与账号展开详情：WorkBuddy 国服/国际服分组展示套餐、额外和总积分，
只汇总就绪账号的有效额度快照，并明确标注未知部分。模型测试限定所选引擎/第三方地址，
不再借其他供应商的同名模型返回成功；开放/下架仍是同名模型全局设置。
WorkBuddy 授权支持临时网络错误重试、过期重建和重复完成幂等；单进程重启后需重新授权，
多副本部署需将授权流程固定到同一实例。设计边界见 [账号池设计](docs/guide/account-pool-design.md)。

**账号状态实时回报**：Gemini Web Cookie 校验/失效/配额；AI Studio 登录态、冷却、模型资格、
额度 Tier 均由上游协议实时同步到管理台。

## 号池调度

- **Gemini Web**：多号轮询 + 配额/认证异常自动切换下一个号
- **AI Studio**：轮询（`round-robin`）或会话粘性（`account-sticky`），单号并发槽位，
  Playground+Build 双额度通道自动降级，模型资格与冷却由池管理
- **模型路由**：`routing.engine_geminiweb/aistudio_models` 显式指定（旧键 engine_a/b_models 仍可读） > 订阅/custom 目录按模型 id 精确命中 >
  Gemini Web / AI Studio 实时目录精确命中（裸名模型归属拥有它的引擎，如 `gemini-argon` → Gemini Web）>
  多模态关键词（image/veo/lyria…）走 AI Studio > `default_engine` > `auto`（AI Studio 优先，
  不可用自动降级 Gemini Web）。除 `default_engine` 与 `auto` 外，命中即「专属」：引擎不可用时
  直接返回该引擎的具体错误，不会被换到别的引擎；AI Studio 收到目录外模型时也不再静默换用
  目录第一个模型
- **按声明接单（不猜、不兜底）**：第三方 Key 号池只把请求交给目录里明确声明了该模型的
  账号；没有账号声明就返回 `404 model_not_found`（错误里写明当前号池缺哪个模型），
  不会再「随便抓一个就绪号」顶替。没拉到模型目录的账号不再对任意模型开放，
  需在管理台获取模型列表或手填 `models`
- **媒体按目录接单**：音乐/视频/生图/语音模型优先交给实时目录或显式声明认领它的引擎；
  第三方 Key、MiniMax H3 与 Flow Music 都能按用途接单，只有无人认领时才回退 AI Studio。
  目标引擎不可用时返回它自己的真实错误（账号与 Worker 状态），不会改投无关第三方 Key
- **按用途选入口**：视频模型发到 `/v1/chat/completions` 时先过用途闸门，能出媒体的引擎
  接单，否则直接 `400 unsupported_endpoint` 并提示改用 `/v1/videos`，不把上游的原始 400
  透给下游；音乐模型同时支持 `/v1/chat/completions` 与 `/v1/music/generations`，两条路径
  的请求字段与响应结构按[统一规范](docs/api/music.md)对齐，Flow Music 的 `flowmusic-*`
  会一次返回 A/B 两首
- **就绪口径**：`/v1/models` 的 `available` 要求「至少一个可用账号的目录里有它」且
  「归属引擎能接单」；AI Studio 的 `Ready()` 还会看 WAA Worker 是否真的起得来，
  账号 ready 但工人为 0 时不再谎报可用

## REST 管理 API（供脚本/二次开发）

首次启动后打开 `/admin`，填写管理员邮箱、密码、昵称和 Redis 连接 URL。密码至少 8 个字符、最多 72 字节，昵称最多 64 个字符。Redis 地址支持 `redis://[user:password@]host:port/db` 和 `rediss://`（TLS）；例如 `redis://127.0.0.1:6379/0` 或 `redis://:password@127.0.0.1:6379/0`，特殊字符请 URL 编码。初始化会验证 Redis 读写权限，成功后只能初始化一次。

先通过 `POST /admin/api/auth/login` 使用邮箱密码获取 `access_token`，管理接口使用 `Authorization: Bearer <JWT>`。JWT 有效期 8 小时，Redis 保存会话；退出后令牌立即失效。Redis 不可用时管理请求返回 503，恢复后可重试。连续登录尝试超过 10 次会限制登录 15 分钟。旧 `server.admin_token` 和 `X-Admin-Token` 已停用。已有数据库升级后会保留号池、Key 和用量，首次访问管理台完成管理员初始化。

```
GET    /admin/api/setup                            查询是否已初始化（公开）
POST   /admin/api/setup                            {email,password,nickname,redis_url}（仅首次）
POST   /admin/api/auth/login                       {email,password} → access_token（公开）
POST   /admin/api/auth/logout                      撤销当前 JWT 会话
GET    /admin/api/auth/me                          管理员邮箱和昵称
GET    /admin/api/overview                          总览统计
GET    /admin/api/accounts                         号池列表（含实时状态）
POST   /admin/api/accounts                         {engine: geminiweb|aistudio, storage_state, label?, email?, locale?, timezone?, proxy?}
POST   /admin/api/accounts/gemini                  兼容入口（自动转换为统一协议）
POST   /admin/api/accounts/aistudio                兼容入口（自动转换为统一协议）
PATCH  /admin/api/accounts/{id}                    {enabled: bool}
PUT    /admin/api/accounts/{id}/credentials        更新 Gemini Cookie {psid, psidts}
POST   /admin/api/accounts/{id}/check              触发健康检测
DELETE /admin/api/accounts/{id}                     删除号（出池+删库+删凭据）
GET    /admin/api/keys                             Key 列表（含额度、倍率、限制与 24h 用量）
POST   /admin/api/keys                             {name, cost_limit?, multiplier?, expires_at?, allowed_models?, rpm_limit?} → 生成 sk- Key
PATCH  /admin/api/keys/{id}                        任意组合 {enabled, name, cost_limit, multiplier, reset_usage, expires_at, allowed_models, rpm_limit}
POST   /admin/api/keys/{id}/regenerate             换发新密钥（旧密钥立即失效，设置保留）
DELETE /admin/api/keys/{id}
GET    /admin/api/usage?days=7&key_id&model        用量聚合（最大 90 天）：usage（旧口径）+ breakdown + totals
GET    /admin/api/usage/records?days&key_id&model&limit&offset   逐请求明细（每页最多 500）
GET    /admin/api/usage/timeseries?days&key_id&model             时间序列（days=1 按小时，否则按天）
GET    /admin/api/usage/export.csv?days&key_id&model             导出明细 CSV（Key 脱敏）
GET    /admin/api/prices                           模型单价（元/百万 Token）、默认单价、可选模型、汇率
PUT    /admin/api/prices                           {model, input, output, cache_read?} 设置模型单价（model 为 * 时设置默认价）
DELETE /admin/api/prices/{model}                   删除单独单价，回落到默认
GET    /admin/api/multipliers                      模型倍率列表、默认倍率、可选模型、计费公式
PUT    /admin/api/multipliers                      {model, multiplier}（model 为 * 时设置默认倍率）
DELETE /admin/api/multipliers/{model}              删除单独倍率，回落到默认
GET    /admin/api/models                           模型目录（含生效倍率）
PATCH  /admin/api/models/{model}                   {enabled?: bool, kind?: chat|image|video|music|speech|embedding|other} 上下架与用途声明
POST   /admin/api/models/batch                     批量上下架 {models, enabled}（去重，单次最多 500）
GET    /admin/api/version                          版本、提交号、Go 版本
GET    /admin/api/status                           引擎详细状态
GET    /admin/api/docs                             OpenAPI 3.1 JSON（可导入 Postman/Insomnia）
# 用户与余额（需要 admin 角色，完整说明见 docs/guide/platform.md）
GET/POST            /admin/api/users                     用户列表 / 新建
GET/PATCH/DELETE    /admin/api/users/{id}                详情 / 修改角色、启停、倍率 / 删除
POST                /admin/api/users/{id}/balance        {amount, note} 调整余额（写流水）
POST                /admin/api/users/{id}/password       重置密码
GET                 /admin/api/ledger                    余额流水
POST                /admin/api/usage/records/{id}/refund 对一次请求退款
GET/POST            /admin/api/redeem-codes              兑换码列表 / 批量生成
PATCH/DELETE        /admin/api/redeem-codes/{id}         启停 / 删除（仅未兑换）
GET                 /admin/api/redeem-codes/export.csv   导出
GET/PUT             /admin/api/settings                  平台设置（开放注册、赠送、默认倍率等）
```

`/admin/api/auth/login` 与 `/api/auth/login` 是同一个登录接口：root 管理员和平台用户都用邮箱密码登录。

### 计费、金额额度与倍率

- 每次 `/v1/chat/completions` 请求记录一条明细：`prompt_tokens`、`completion_tokens`、`total_tokens`。
  AI Studio 和 upstream 引擎返回的真实用量直接采用；拿不到时（Gemini Web、流式响应等）按文本长度估算，
  明细中 `estimated: true`，管理台显示「估算」。
- 计费：`cost_micros = ⌈(未缓存输入 × 输入单价 + 缓存输入 × 缓存单价 + 输出 × 输出单价) × 模型倍率 × Key 倍率 × 用户倍率⌉`。
  单价为人民币元 / 百万 Token（数值上等于微元 / Token），按「精确模型 → `*` 默认 → ¥1」查找，可在管理台「计费」页维护；
  Key 倍率即分组默认倍率（默认 1）；用户倍率只对用户自己创建的 Key 生效（管理员 Key 恒为 1）。失败请求不计费。
- 用户 Key 的扣费在写用量记录的同一个事务里从用户余额扣除，并写一条余额流水；余额 ≤ 0 后返回
  `402 {"error":{"type":"insufficient_quota","code":"insufficient_balance"}}`。管理员 Key 不涉及余额，行为不变。
- Key 的 `cost_limit > 0` 时，`cost_used ≥ cost_limit` 的新请求返回
  `429 {"error":{"type":"insufficient_quota","code":"cost_limit_exceeded",...}}`，并附带
  `X-Web2api-Cost-Limit` / `X-Web2api-Cost-Used` 响应头。扣减发生在请求完成后，所以越线的那次请求（以及并发请求）可能略超额度。
- 其他限制：过期 `401 key_expired`；模型不在白名单 `403 model_not_allowed`（聊天、视频、Gemini 原生路径中的 `models/{id}` 与 JSON 体 `model` 都会检查）；
  超过每分钟上限 `429 rpm_limit_exceeded`（含 `Retry-After`）。
- 只有 `/v1/chat/completions` 产生按 Token 的费用明细；`/v1/videos` 按秒 × 视频每秒单价扣费；多模态透传与 Gemini 原生路由受 Key 的启停、过期、额度、白名单与 RPM 约束。

### 前端构建

前端源码在 `web/`（React 19 + TypeScript + Tailwind CSS v4 + shadcn/ui），构建链完全不用 Node：
[webfront](https://github.com/plunjoin/webfront) 的 `wf build` 负责打包，Tailwind 官方 standalone
可执行文件负责生成 CSS。产物输出到 `internal/webui/dist/`，由 `//go:embed` 内嵌进二进制，不访问任何 CDN。
**构建产物已提交到仓库，只运行 `go build` 即可，无需任何前端工具链。** `web/` 根目录只保留
`package.json`（依赖声明）、`package-lock.json`（`wf install` 的输入）和 `tsconfig.json`
（JSX / `@/` 别名，webfront 直接读取）；Vite 时代的配置已全部删除，不要在这里跑 npm。修改前端后：

```bash
go run ./tools/web build   # wf install + Tailwind + wf build → internal/webui/dist
go build -o web2api.exe .  # 重新内嵌前端并启动
```

第一次构建会按需做两件事（都已 gitignore）：
- 按 `web/package-lock.json` 把前端依赖拉到 `web/wf_modules/`（纯 Go 安装器，不跑 npm）；
- 从 GitHub release 下载与 `tailwindcss` 同版本的 standalone CLI 到 `web/.tools/`（约 100MB）。

构建完成后把 `internal/webui/dist/` 的变化一并提交：发布脚本只执行 `go build`，不会重建前端。
Docker 镜像构建时也在 Go 阶段执行 `go run ./tools/web build`，所以镜像总是使用与源码一致的前端。
入口文件 `assets/client.js` / `client.css` 使用固定文件名，页面里的引用会追加 `?v=<内容哈希>`；
分包文件名自带哈希（如 `assets/chunks/chunk-4FVB6RQZ.js`），网关对它们返回 `immutable` 长缓存；
入口页面 `no-store`，升级后不会混用旧资源。

管理台的「接口文档」页会读取同一份 OpenAPI 文档，也可以直接下载
`/admin/api/docs` 的 JSON 文件。管理接口统一返回 JSON，失败响应示例：

```json
{"error":"JWT 无效或已过期"}
```

### 调用示例

```bash
# 登录获取 JWT（将响应中的 access_token 设置为 ADMIN_JWT）
curl -X POST http://localhost:8800/admin/api/auth/login \
  -H "Content-Type: application/json" \
  -d '{"email":"admin@example.com","password":"你的密码"}'

# 查看号池总览
curl http://localhost:8800/admin/api/overview \
  -H "Authorization: Bearer $ADMIN_JWT"

# 创建客户端 Key
curl -X POST http://localhost:8800/admin/api/keys \
  -H "Authorization: Bearer $ADMIN_JWT" \
  -H "Content-Type: application/json" \
  -d '{"name":"生产客户端"}'

# 拉取最近 30 天用量
curl "http://localhost:8800/admin/api/usage?days=30" \
  -H "Authorization: Bearer $ADMIN_JWT"

# 创建限额 Key：¥1.00 额度、0.5 倍、30 天后过期、只允许 gemini-3.5-* 模型、每分钟 60 次
curl -X POST http://localhost:8800/admin/api/keys \
  -H "Authorization: Bearer $ADMIN_JWT" -H "Content-Type: application/json" \
  -d "{\"name\":\"团队A\",\"cost_limit\":1000000,\"multiplier\":0.5,\"expires_at\":$(( $(date +%s) + 30*86400 )),\"allowed_models\":[\"gemini-3.5-*\"],\"rpm_limit\":60}"

# 设置模型倍率（* 为默认倍率）
curl -X PUT http://localhost:8800/admin/api/multipliers \
  -H "Authorization: Bearer $ADMIN_JWT" -H "Content-Type: application/json" \
  -d '{"model":"gemini-3.1-pro-preview","multiplier":4}'

# 重置某个 Key 的已用额度
curl -X PATCH http://localhost:8800/admin/api/keys/1 \
  -H "Authorization: Bearer $ADMIN_JWT" -H "Content-Type: application/json" \
  -d '{"reset_usage":true}'
```

## 对外 API（客户端接入）

官方 Gemini 全参数调用：设置服务器环境变量 `WEB2API_GEMINI_API_KEY`，客户端将 Google SDK 的 Base URL 设为 `http://localhost:8800/gemini`，apiKey 填管理台创建的 `sk-` Key。Interactions、agent、沙箱、工具、后台任务、SSE 恢复及 Files 上传使用官方后端；详细配置和示例见[官方后端接入](docs/api/gemini-official.md)。原有网页登录态账号池继续通过下面的 OpenAI 兼容接口调用。

| 配置项 | 值 |
|---|---|
| Base URL | `http://localhost:8800/v1` |
| API Key | 管理台创建的任意 `sk-` Key |
| 文本模型 | `gemini-flash` / `gemini-pro`（Gemini Web），`/v1/models` 实时聚合所有引擎与账号目录 |

完整对外接口文档：`GET /v1/docs`（OpenAPI 3.1，可导入 Postman/Insomnia）。

Gemini 官方参数审计（2026-10-07）：[参数映射与实现遗漏](docs/api/gemini.md)、[官方全部字段对照](docs/api/gemini-schema.md)、[中文参考详解](docs/api/gemini-reference.md)。完整表由保存的官方 OpenAPI 自动生成，包含请求、响应、工具、agent、沙箱和 SSE 的深层字段。新增[官方 Gemini 后端](docs/api/gemini-official.md)，启用后官方 Interactions 参数和 SSE 完整转发；网页登录态聊天的字段限制单独标注。

生成接口的模式选择、参数、cURL 与响应读取示例见[视频生成](docs/api/videos.md)、[图片生成](docs/api/images.md)、[音频生成](docs/api/audio.md)、[音乐生成（统一规范）](docs/api/music.md)。默认 native 模式中，图片和音频通过 `/v1/chat/completions` 返回媒体链接。图片尺寸是顶层 `image_size`（`512` / `1K` / `2K` / `4K`；AI Studio 要求 K 大写，Flow 大小写均可），Flow 图片画幅是顶层 `aspect_ratio`。Flow 公开图片模型只有 `gemini-3.1-flash-image` 和 `gemini-3.1-flash-lite-image`，旧的带后缀 ID 仍是别名。Omni 视频分辨率是顶层 `resolution`（`4k`，k 小写）。视频长任务走 `POST /v1/videos`，所有视频模型通用：生成方式用 `mode`（`text_to_video` / `image_to_video` / `first_last_frame`，图生需显式指定），档位用 `quality`（仅 Flow `veo-3.1`），画幅用 `aspect_ratio`，时长用 `seconds`，分辨率用 `resolution`，参考素材用 `images`（每项 `{url, role}`）。`GET /v1/models` 只列模型和用途，不返回视频参数能力；Flow / AI Studio 会预校验部分参数，第三方由上游校验。`/v1/images/generations` 对 Flow 和 AI Studio native 会转成内部生成；`/v1/audio/speech` 走透传，由上游实现；`/v1/music/generations`（别名 `/v1/audio/generations`）是音乐生成统一入口，所有供应商共用同一套请求字段与响应结构，Flow Music 模型（`flowmusic-*`）由网关原生生成并一次返回两首，见[音乐生成（统一规范）](docs/api/music.md)与[Flow Music 音乐生成](docs/api/flowmusic.md)。**视频模型不能走 `/v1/chat/completions`**（AI Studio native 除外，它能把媒体塞进 chat 响应），误发会返回 `400 unsupported_endpoint`；音乐模型可走 `/v1/chat/completions` 或 `/v1/music/generations`。
端点：`POST /v1/chat/completions`（SSE 流式 + 非流式）、`GET /v1/models`、
`GET /health`、`GET /v1/accounts`。视频使用独立长任务接口：
`POST /v1/videos` 创建、`GET /v1/videos/{id}` 轮询、
`GET /v1/videos/{id}/content` 下载完成的视频；各引擎自己翻译成上游协议，
对外字段不区分提供方。多模态透传
（`/v1/images|videos|audio|music|files|embeddings`）按模型路由：请求体模型命中
custom（第三方 Key）目录时转发对应上游（native 模式即可用，如 Google
OpenAI 兼容端的 `gemini-embedding-*` 向量模型）；未命中时回退 AI Studio
upstream 模式透传。音乐模型（如 `lyria-3.5`）请走 `POST /v1/music/generations`，那是所有音乐供应商共用的统一入口。

### 一键导入 CC Switch（Codex / Claude Code）

管理台/控制台的 API 密钥页提供「导入 CC Switch」：生成 `ccswitch://` Deep Link
（CC Switch v4+），一键把该密钥导入为 Codex 或 Claude Code 供应商。配置要点：

- **模型列表随导入写入**：Deep Link 的 `config` 载荷里带 `modelCatalog`
  （取自 `GET /v1/codex/catalog`，已按该 Key 的白名单与上下架过滤），
  导入后 CC Switch 供应商的模型列表就是这些模型。`ccswitch://` 协议本身
  只有单数 `model` 参数，没有模型数组字段，列表只能这样带过去
- Codex：`wire_api = "responses"` / `apiFormat = openai_responses` 直连网关
  `POST /v1/responses`（Codex 已移除 `wire_api = "chat"`，旧值会导致无法启动）。
  直连支持工具调用，Codex 的 shell / apply_patch 能正常跑；前提是该模型落到
  支持 function calling 的上游（custom、AI Studio、GPT）
- Claude Code：`apiFormat = openai_chat`，CC Switch 开启本地路由，把 Anthropic
  Messages 翻译成 Chat Completions 再进网关
- `model_catalog_url` 指向 `GET /v1/codex/catalog`（`Bearer` 或 `?key=` 鉴权）：
  Codex 从该 URL 动态拉取模型目录，号池变化后无需重改配置
- 目录条目与 `cc-switch-model-catalog.json` / 官方 `models_cache.json` 同构
  （`visibility` 枚举只有 `list/hide/none`，`support_verbosity` 等为必填字段）
- Claude Code 注意：网关没有 Anthropic `/v1/messages` 端点，不能把
  `ANTHROPIC_BASE_URL` 直接指向网关，必须经 CC Switch 本地路由转换

### 本机一键导入 AI Studio 登录态

用户可以在自己的电脑上打开可见浏览器完成登录，脚本会把登录态通过管理员 API
提交到后端；后端会写入 `auth/<邮箱>/storage-state.json` 并立即加入账号池。电脑上需要
Node.js 18+、npm 和 curl（建议使用 HTTPS 后端地址）：

```bash
curl -fsSL https://你的VPS地址:8800/tools/export-storage.sh -o /tmp/web2api-export.sh
sh /tmp/web2api-export.sh
```

脚本会提示后端地址、管理员 JWT 和 AI Studio 邮箱，随后打开本机 Chrome。完成登录后按
Enter，账号会自动提交到 `/admin/api/accounts`。脚本只在本机临时目录安装 Playwright，
结束后删除临时目录；不会把 JWT 放进 URL。Windows 请在 WSL 或 Git Bash 中运行。

### 管理台一键升级镜像

Docker 部署可启用 `docker-compose.upgrade.yml`，之后在管理台「系统升级」检查并下载最新镜像，一键替换容器。重启期间面板自动重连，启动失败时恢复旧容器，保留现有配置和数据卷。首次启用步骤及私有仓库配置见 [Docker 部署文档](docker/README.md#面板一键升级)。

## 账号从哪来

**统一账号协议**：所有新账号都提交 AI Studio 协议的 `storage-state.json` 到
`POST /admin/api/accounts`。`engine=aistudio` 直接进入 AI Studio 号池；`engine=geminiweb` 会从同一份
状态中提取 `__Secure-1PSID` / `__Secure-1PSIDTS`，进入 Gemini 号池。旧的两个子路径仍可用，
会自动转换后走统一流程。

**AI Studio 号**：三选一——
1. 管理台粘贴 `storage-state.json` 内容（浏览器插件导出）；
2. 把已有的 `auth/<邮箱>/` 目录整个放到 web2api 目录下，启动时自动扫描入池并登记；
3. 配置 `auth_states` 指向已有的 auth 目录，或改用 `mode: upstream` 直接转发。

## 运行日志与审计

**运行日志**由 `server.log_level`（`debug | info | warn | error`，启动参数 `-v` 等价 debug）控制，
同时写到 stdout 和 `log_dir`（默认 `db_path` 同级的 `logs/`）：

- 文件名为 `web2api-YYYYMMDD.log`，单文件超过 `log_max_size_mb` 自动切分为 `-2`、`-3`…；
- 超过 `log_max_days` 的旧文件在启动/切分时自动清理；
- 文件不可写或运行中写入失败时自动降级为只写 stdout，不影响业务；
- 内嵌引擎里的 `slog` 调用经统一桥接，与管理台、网关使用同一套级别与文件；
- 请求失败会输出一行结构化日志：`model`、实际 `engine`、接单 `account`、`client`、
  `status`、`kind`（失败类别）与 `path`（换号/换供应商轨迹）。上游模型测试失败也会记录
  `model / engine / provider / kind` 与完整上游错误。

**请求调用日志**（用量明细）在原有字段上新增 `error_kind`、`attempts` 与 `client_ip`：
每条请求记录调用方来源 IP（反代头优先），失败类别可用于聚合，尝试轨迹记录每次换引擎
及其耗时与错误，请求记录同时保存实际接单账号；管理台「用量 → 请求详情」可直接展开。
普通用户只看到脱敏后的错误，不会看到号池账号与尝试轨迹。

**管理操作审计**写入 SQLite `audit_logs`，覆盖登录/退出、用户与余额、自助改密/昵称/Key/兑换、
兑换码、账号、API Key、模型上下架、计费倍率、路由、设置与升级等关键动作；记录操作人、身份、
来源 IP、对象、摘要、结果与错误，通过 `GET /admin/api/audit-logs` 查询，管理台「系统 → 审计日志」浏览。
审计记录只追加，不提供修改或删除接口。

## 存储

SQLite（`data/web2api.db`，纯 Go 驱动无 cgo）：`accounts`（号池凭据与状态）、
`api_keys`（Key 分发）、`usage_log`（用量明细）、`cookie_sessions`（完整 Cookie 会话）、`gemini_upload_sessions`（官方断点上传会话）、`admin_settings`（管理员邮箱、昵称、bcrypt 密码哈希、Redis URL 和随机 JWT 签名密钥）。Redis 存储带过期时间的管理员登录会话与登录尝试计数，不保存业务数据。备份 SQLite 时请停止服务后拷贝 `data/` 目录；Redis 会话丢失时重新登录即可。Redis URL 可能含密码，数据库需要妥善保管；敏感目录 `data/`、`auth/` 勿提交 Git。

## 打包与部署

仓库提供跨平台发布脚本（位于 `deploy/`），默认一次生成 Windows（amd64/arm64）、Linux（amd64/arm64/armv7）和 macOS（Intel/Apple Silicon）共 7 个发布包。详细的产物结构、Windows/Linux/macOS/Docker 部署步骤见 [deploy/README.md](deploy/README.md)。

在仓库根目录执行：

```powershell
# Windows PowerShell：Windows 包为 zip，其余目标为 tar.gz
.\deploy\build.ps1 -Version v1.0.0
```

```bash
# Linux/macOS/WSL：所有目标生成 tar.gz
chmod +x deploy/build.sh
./deploy/build.sh v1.0.0
```

产物写入 `dist/`，并生成 `SHA256SUMS`。发布包只带示例配置（Linux 包另带 `/opt/web2api` 路径模板），不会带本机的数据库、Cookie 或 auth 凭据。

## 测试与构建

前端已构建并内嵌在程序中，运行时不需要访问 CDN，普通 Go 构建不需要 Node.js。修改 Go 或前端源码后，
先停止正在运行的旧程序，再执行下面的构建命令并重新启动。修改 `web/` 下的前端时，先执行
`go run ./tools/web build` 更新 `internal/webui/dist`。

```powershell
go vet ./...
go test ./...
go build -o web2api.exe .
```

各包的单元测试随仓库分发，`go test ./...` 直接运行；根目录 `test/` 仅用于本地集成测试，已在 `.gitignore` 中。

## 目录结构

```
main.go                     入口（go run . / go build .）
internal/geminiapi/          官方 Gemini 后端（全参数 / SSE / 上传）
internal/store/              SQLite：账号 / Key / 用量 / 用户 / 余额流水 / 兑换码
internal/config/             YAML 配置 + 环境变量
internal/model/              OpenAI 协议数据结构
internal/engine/             引擎接口定义
internal/engine/geminiweb/   Gemini Web：gemini 网页协议（请求/流式/Cookie/模型）
internal/engine/upstream/    OpenAI 兼容上游（upstream 模式 AI Studio）
internal/provider/           多引擎装配 + 动态号池 + 调度路由（manager.go）
internal/gateway/            OpenAI 网关（动态 Key 鉴权 + 用量埋点）
internal/session/            Redis 会话通信（支持 ACL、数据库和 TLS）
internal/admin/              JWT 登录、管理 REST API（/admin/api/*）与用户 API（/api/*）
internal/webui/              内嵌前端（/admin、/console、/login、/register）
tools/web/                   前端构建入口（go run ./tools/web build；webfront + Tailwind standalone）
web/                         前端源码（React + shadcn/ui；package.json / package-lock.json / tsconfig.json + src）
internal/limiter/           令牌桶限流
internal/aistudio/          AI Studio 协议内核（AI Studio 私有协议 + 纯 Go Worker，MIT）
internal/aistudio/waa/      BotGuard（WAA）纯 Go VM，内嵌 goja 执行官方解释器
internal/aistudio/fingerprint/  账户浏览器指纹生成
```
