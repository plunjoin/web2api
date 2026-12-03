# Flow Music 音乐生成

`flowmusic` 引擎把 [Flow Music](https://www.flowmusic.app)（Google Lyria 3.5 / Lyria 3 Pro）网页号接入号池。网页端每次生成都会产出 **A / B 两个版本**，网关把两首都返回（`data[0]` 是 A 版，`data[1]` 是 B 版）。

> Flow Music 是**音乐生成统一规范**的基准：所有音乐生成接口（Flow Music、AI Studio 原生、AI Studio upstream、第三方 OpenAI 兼容上游）都共用同一套请求字段与响应结构。本文写的是 Flow Music 特有的部分（账号导入、一次返回 A/B 两首）；请求字段与响应结构的完整说明见[音乐生成统一规范](/api/music)。

| 模型 ID | 上游 `selected_model` | 用途 |
| --- | --- | --- |
| `flowmusic-lyria-3.5` | `Lyria 3.5` | music（默认旗舰） |
| `flowmusic-lyria-3-pro` | `Lyria 3 Pro` | music |

上游 `/models` 目录里出现新的 Lyria 模型时（例如 `Lyria 4`），会自动以 `flowmusic-lyria-4` 的 ID 出现在 `GET /v1/models`。只有该引擎有就绪账号时，公开模型列表里才会出现这些模型。

> 目前只接入了「生成歌曲」。音乐视频、续写/扩展、翻唱、分轨下载等能力**还不支持**。

## 导入账号

管理台 → 号池 → 添加账号 → **Flow Music**。凭据只保存在本机 SQLite，管理接口和日志都不会回显。下面三种方式任选一种：

1. **Cookie（推荐）**：登录 www.flowmusic.app，打开 DevTools → Application → Cookies → `https://www.flowmusic.app`，复制 `sb-sb-auth-token.0` 与 `sb-sb-auth-token.1` 的值（以 `base64-` 开头的那段是第 0 块）。只有一块时只填第一个框。也可以把整行 `Cookie:` 请求头，或 Playwright/扩展导出的 cookies JSON 粘进「Cookies」框，网关会自己找出 `sb-*-auth-token.N` 分块并按序拼接。
2. **会话 JSON**：`sb-sb-auth-token` 解码后的 Supabase 会话（含 `access_token` / `refresh_token` / `expires_at`）。
3. **只填 `refresh_token`**：网关启动后会马上用它换一次 access token。

### anon apikey

刷新会话需要 Supabase 的公开 anon key。它不是账号密钥，但**不写进仓库**，需要自行抓取：DevTools → Network，筛选 `sb.flowmusic.app`，打开任意一个 `/auth/v1/...` 请求，复制请求头 `apikey` 的值。抓到后填到下面任意一处，账号级优先：

- 账号凭据里的 `apikey` 字段（管理台添加/编辑 Flow Music 账号时填）；
- 配置文件里的 `engines.flowmusic.anon_key`。

```yaml
engines:
  flowmusic:
    enabled: true
    proxy: ""          # 访问 flowmusic.app 需要代理时填，账号级 proxy 优先
    anon_key: ""       # 从 sb.flowmusic.app 请求头 apikey 抓取；不要提交到仓库
    timeout_seconds: 300
    refresh_seconds: 1500  # 空闲续期间隔，默认 25 分钟；0 表示使用默认值
```

两处都没填时，access token 一过期（约 1 小时）就无法续期，账号状态会报「缺少 Supabase anon key」并停止接单。

### refresh_token 轮换（务必看）

Supabase 的 refresh_token **用一次就作废**，并且有重放检测：同一个旧 token 被用两次，整个会话会被吊销。所以：

- 导入后，**不要**在原浏览器里退出登录，也**不要**继续用那个浏览器会话（它会拿已经作废的旧 token 刷新，把会话一起吊销）。最好用单独的浏览器 Profile 登录一次，导出后关掉。
- 网关对每个账号的刷新是单飞的，轮换后的新 token 在释放锁之前先写回数据库，重启后能接着用。
- 服务启动后会按 `engines.flowmusic.refresh_seconds`（默认 1500 秒 / 25 分钟）在进程内给空闲账号续期，不依赖生成请求；access_token 仍充足时不会额外轮换。不要用管理台「立即检查」代替这次续期。
- 刷新被拒（400/401/403）时账号状态显示「需要重新导入」，此时重新粘一次 Cookie 即可。
- 同一份会话不要同时导入到两个网关实例。

## 生成：`POST /v1/music/generations`

请求字段与响应结构是[统一规范](/api/music)，Flow Music 在此之上多两点：**一次返回 A / B 两首**，以及**支持 `bpm` / `seed` / 精确时长**。

```bash
curl http://localhost:8800/v1/music/generations \
  -H 'Authorization: Bearer sk-xxxxxxxx' \
  -H 'Content-Type: application/json' \
  -d '{
    "model": "flowmusic-lyria-3.5",
    "prompt": "short lofi piano loop, warm vinyl crackle",
    "instrumental": true,
    "duration": 90,
    "bpm": 90,
    "seed": 12345
  }'
```

一首歌通常要 1～3 分钟。请求会一直等到两个版本都生成好再返回，客户端超时请设到 5 分钟以上。

字段的完整说明（别名、范围、默认值）见[统一规范](/api/music)；Flow Music 特有的两点：

| 字段 | 说明 |
| --- | --- |
| `duration` | 60–180 秒，默认 60 秒；`0` 或 `"auto"` 交给上游决定。超出范围会夹到边界并在 `warnings` 里提示 |
| `bpm` | 1–999，会以 `, 90 bpm` 的形式拼到风格描述后面（与网页端一致） |
| `seed` | 0–2^53-1，同一 seed + 同一参数可复现 |
| `response_format` | 默认返回 JSON。`wav` / `m4a` / `audio` / `binary` 时直接返回**第一首（A 版）**的音频二进制，响应头 `X-Web2api-Music-Clip-Count` 给出本次一共生成了几首。上游不提供 mp3 |

### 响应（示例数据）

以下 ID 和地址都是编造的示例，只用来说明结构：

```json
{
  "created": 1796140800,
  "model": "flowmusic-lyria-3.5",
  "data": [
    {
      "index": 0,
      "variant": "A",
      "clip_id": "00000000-0000-4000-8000-00000000000a",
      "operation_id": "op-example-a",
      "title": "Vinyl Rain",
      "url": "https://storage.example.com/clips/00000000-0000-4000-8000-00000000000a.m4a",
      "mime_type": "audio/mp4",
      "audio_url": "https://storage.example.com/clips/00000000-0000-4000-8000-00000000000a.m4a",
      "wav_url": "https://storage.example.com/clips/00000000-0000-4000-8000-00000000000a.wav",
      "image_url": "https://storage.example.com/assets/example-a.jpg",
      "duration": 90.2,
      "lyrics": "[Instrumental]",
      "text": "[Instrumental]",
      "has_vocals": false
    },
    {
      "index": 1,
      "variant": "B",
      "clip_id": "00000000-0000-4000-8000-00000000000b",
      "operation_id": "op-example-b",
      "title": "Vinyl Rain",
      "url": "https://storage.example.com/clips/00000000-0000-4000-8000-00000000000b.m4a",
      "mime_type": "audio/mp4",
      "audio_url": "https://storage.example.com/clips/00000000-0000-4000-8000-00000000000b.m4a",
      "wav_url": "https://storage.example.com/clips/00000000-0000-4000-8000-00000000000b.wav",
      "duration": 89.7,
      "has_vocals": false
    }
  ],
  "usage": {"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0, "estimated": false},
  "music": {
    "selected_model": "Lyria 3.5",
    "sound_prompt": "short lofi piano loop, warm vinyl crackle, 90 bpm",
    "lyrics_text": "[Instrumental]\n[End - 1:30]",
    "ghostwriter": "standard",
    "instrumental": true,
    "duration_seconds": 90,
    "bpm": 90,
    "seed": 12345,
    "a_b_test_id": "ab-example"
  }
}
```

- `data[].index` 由网关按顺序重新编号（从 0 开始），`variant` 是大写的版本标识（`A` / `B`）。
- 音频和封面地址都是公开存储，下载**不需要**带 Authorization。`audio_url` 是 m4a（AAC），`wav_url` 是无损 WAV，`image_url` 是封面 JPEG（常见约 1408×768）。封面通常比音频晚几秒到一两分钟；等不到时 `image_url` 为空，并出现在 `warnings` 里。
- `music` 是生成元信息（统一规范里的字段）：`selected_model` 是上游真正接单的模型，`sound_prompt` / `lyrics_text` 是实际生效的风格描述与歌词，`duration_seconds` / `bpm` / `seed` 是实际使用的参数，`a_b_test_id` 是上游的 A/B 批次 ID。
- `warnings` 只在有提示时出现，例如时长被夹紧、上游只返回了一个版本、某个版本失败（另一首仍然返回）、首次 `tool_call_failure` 已自动重试。
- 也可以用 `/v1/chat/completions` 调这两个模型：取最后一条 user 消息当 prompt，按纯音乐、60 秒生成，回复内容是两首的 Markdown 音频链接。

### 错误

| HTTP | 场景 |
| --- | --- |
| 400 | 参数不合法（seed / bpm / duration 超范围、缺 prompt、ghostwriter 非法）；或上游内容审核拒绝（moderation） |
| 402 | 积分不足 |
| 404 | 模型不存在或已下架 |
| 429 | 上游限流 |
| 502 | 上游失败（含连续两次 `tool_call_failure`）、凭据失效 |
| 503 | 无可用账号，或被 Cloudflare 拦截 |
| 504 | 超过 `timeout_seconds` 仍未完成 |

上游一旦接单（拿到 job），失败时不再换号重试，避免一次请求扣两份积分。接单之前的失败（凭据失效、限流、Cloudflare）会自动换到下一个账号，并给出错的账号设置冷却。

## 实现说明

一次生成的流程（与网页端一致）：

1. `POST /__api/conversation/create {}` 新建会话（凭据里写了固定 `conversation_id` 时直接复用）。接口返回 404/405 时退回 `conversation_id: null`，上游会在流里下发新会话 ID。
2. `POST /__api/producer/tool-call`，工具 `audio__create_song`，参数 `sound_prompt` / `lyrics_id` / `seed` / `title`；歌词放在 `client_context.lyrics_id_map`，`lyrics_id` 是歌词文本的 UUIDv5（与网页端算法一致；纯 `[Instrumental]` 或空歌词时为空串）。
3. `GET /__api/messages/{job_id}/stream`（SSE），从 `tool-return` 里读 A 版 `operation_id` / `clip_id`、B 版 `operation_id_b` / `clip_id_b` 和 `a_b_test_id`。断流时带 `last_id` 续接，最多 3 次。
4. 两个版本并行轮询 `GET /__api/audio-create-song-status/{operation_id}`，直到 `complete` / `error` / `flagged`。
5. `POST /__api/clips {"clip_ids": [...]}` 取标题、时长、音频地址和封面。音频就绪后如果还没有 `image_url`，再继续轮询最多 90 秒（`engines.flowmusic.image_wait_seconds`，可改）。仍没有时会探测公开地址 `https://storage.googleapis.com/producer-app-public/assets/{operation_id}.jpg`（封面不在 `/clips/{clip_id}.jpg`）。还没有就先返回音频，并在 `warnings` 里说明。`video_url` 若上游提供会一并返回，但不会为视频额外等待。

已知限制：

- 上游并不总是返回 A/B 两个版本：tool-return 里没有 `clip_id_b` / `operation_id_b` / `a_b_test_id` 时，响应只有 `data[0]`，并在 `warnings` 里说明。网页端同样把 B 版当作可选。
- `/clips/auth-user` 兄弟版本兜底、Ghostwriter Pro 尚未全部在线验证。刷新端点与 `POST /__api/conversation/create` 已在联调中验证。
- 状态接口在 `complete` 之前的中间状态值以上游为准，网关只认终态。
- 不支持 mp3 输出、续写、翻唱、分轨；音乐视频若上游给了 `video_url` 会原样返回，但本引擎不会主动生成或等待视频。
- 封面晚于音频出现是正常的。默认最多再等 90 秒；超时仍返回音频。
