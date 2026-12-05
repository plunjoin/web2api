# 视频任务

视频接口采用长任务模式：创建任务、轮询状态、下载内容。`POST /v1/videos`、`GET /v1/videos/{id}`、`GET /v1/videos/{id}/content` 对所有视频模型通用，不区分提供方：AI Studio 原生（Veo）、Google Flow（Veo / Omni）、第三方 OpenAI 兼容视频（Sora、Kling 等）和 MiniMax 原生 H3 都走这三条路由。

生成方式、档位、画幅与时长是请求参数，不编码进模型 ID；同一个模型配合不同参数会映射到上游不同的模型键，由承接的引擎翻译。`GET /v1/models` 只返回模型 ID、`kind` 等目录信息，不返回视频参数能力；具体取值取决于模型和上游。

参数校验因引擎而异：Flow 与 AI Studio 会在提交前校验部分取值，不支持时返回 `400`；第三方 / MiniMax 不做统一预校验，由上游判断，失败通常以 `502` 返回。图生视频请显式传 `mode: "image_to_video"`；省略 `mode` 不会因为带了图片就自动切换。

## 创建任务

`POST /v1/videos` 返回 `202 Accepted`：

```bash
curl http://localhost:8800/v1/videos \
  -H 'Authorization: Bearer sk-xxxxxxxx' \
  -H 'Content-Type: application/json' \
  -d '{
    "model": "veo-3.1",
    "prompt": "一只橘猫在雨后的东京街头奔跑",
    "mode": "text_to_video",
    "quality": "fast",
    "seconds": 8,
    "aspect_ratio": "16:9",
    "resolution": "1080p"
  }'
```

### 请求参数

| 参数 | 必填 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `model` | 是 | 无 | 视频模型 ID，以 `GET /v1/models` 的实际目录为准 |
| `prompt` | 是 | 无 | 视频内容描述，不能全为空白 |
| `mode` | 否 | 由引擎决定 | 生成方式，取值见下表。图生视频请显式传 `image_to_video` |
| `quality` | 否 | 模型默认档 | 生成档位：`lite`、`fast`、`quality`。仅 Flow 的 `veo-3.1` 家族使用，其他引擎会忽略 |
| `seconds` | 否 | 模型默认时长 | 时长（秒），整数、整数文本或带单位文本，如 `8`、`"8"`、`"8s"` |
| `aspect_ratio` | 否 | 模型默认画幅 | Flow 支持 `16:9`、`9:16`、`1:1`，也可写 `landscape`、`portrait`、`square`；AI Studio 常见 `16:9`、`9:16`；MiniMax 另支持 `4:3`、`3:4`、`21:9`；第三方原样发送 |
| `resolution` | 否 | 由上游决定 | 首选分辨率。Flow / AI Studio：`360p`、`720p`、`1080p`、`4k`（`4k` 的 k 小写）；MiniMax：`768P`、`1080P`、`2K`、`4K`，也接受 `宽x高` 并按高度换算档位；第三方原样发送 |
| `n` | 否 | `1` | 结果数量。仅部分第三方上游可能按 `n` 生成多条；Flow / AI Studio / MiniMax 通常只返回 1 条 |
| `images` | 否 | 无 | 参考素材，每项 `{url, role}`，见下面 |

`duration_seconds`、`duration` 是 `seconds` 的旧写法，非零时 `duration_seconds` 优先；`aspectRatio` 是 `aspect_ratio` 的旧写法。这些字段仍接受，但不再推荐。

`size` 是旧的辅助字段，**不等同于 `resolution`**：Flow 忽略 `size`；AI Studio 只在 `resolution` 为空时回退到 `size`；MiniMax 用 `size` 推算分辨率档位；第三方把两者分别发给上游。新请求请使用 `resolution`。

`negative_prompt`、`seed`、`audio`、`extra` 目前不会透传到内置引擎的上游，传了会被忽略。当前所有内置引擎都不消费源视频：`mode=extend` 或非空 `video` 会直接返回 `400 unsupported_parameter`（Flow 的旧 `-extend` 别名同样返回 `400`），不会静默按文生视频处理。

### 生成方式（mode）

| `mode` | 含义 | 需要的素材 |
| --- | --- | --- |
| `text_to_video` | 文生视频 | 无 |
| `image_to_video` | 图生视频 | 1 张首帧图片；Flow 也接受 2 张并按首尾帧处理 |
| `first_last_frame` | 首尾帧 | 两张图片，Flow 按数组顺序取首帧和尾帧 |

不同模型支持的生成方式不同。Flow 的图生 / 首尾帧走同一套图生模型键，按参考图数量区分；AI Studio 支持文生视频和 data URI 首帧图生视频；第三方 / MiniMax 是否接受参考图由上游决定。不支持的组合由 Flow / AI Studio 在提交前返回 `400`，第三方通常由上游报错。

### 参考素材（images）

`images` 是数组，每项一张图：

| 字段 | 说明 |
| --- | --- |
| `url` | 必填，http(s) 地址或 data URI |
| `role` | 用途：`first_frame`（首帧）、`last_frame`（尾帧）、`reference`（参考图）。省略视为 `reference` |

不同引擎对 `role` 的依赖不同：

- Flow 主要按数组顺序使用参考图，不按 `role` 过滤；`image_to_video` 会把参考图上传后按数量处理：1 张走首帧，2 张走首尾帧，超过 2 张会报错。`first_last_frame` 取前两张。
- AI Studio 只使用首帧，且必须是 `data:image/...;base64,...`；HTTP(S) 地址会返回 `400`。没有显式 `first_frame` 时，只有恰好一张参考图才会被当作首帧；多张无 `first_frame` 的图片会被忽略。
- 第三方 / MiniMax 只把参考图按顺序发送给上游，`role` 不进入上游请求。

首尾帧示例：

```json
{
  "model": "veo-3.1",
  "prompt": "镜头从森林缓缓推近湖面",
  "mode": "first_last_frame",
  "quality": "lite",
  "seconds": 6,
  "images": [
    {"url": "https://example.com/forest.png", "role": "first_frame"},
    {"url": "https://example.com/lake.png", "role": "last_frame"}
  ]
}
```

旧的 `image_urls` 仍接受，每个地址按顺序作为参考图。

### 创建响应

创建成功返回 `202`。响应中的 `id` 用于后续查询，此时还没有视频文件：

```json
{
  "id": "video_abc123",
  "object": "video",
  "status": "in_progress",
  "model": "veo-3.1",
  "created_at": 1760000000,
  "seconds": "8",
  "progress": 0
}
```

`progress` 始终存在，取值为 0 到 100 的整数；创建响应固定为 `0`。

## 查询和下载

将示例 `video_abc123` 替换为创建响应中返回的真实 `id`。

```bash
curl http://localhost:8800/v1/videos/video_abc123 \
  -H 'Authorization: Bearer sk-xxxxxxxx'

curl http://localhost:8800/v1/videos/video_abc123/content \
  -H 'Authorization: Bearer sk-xxxxxxxx' \
  -o output.mp4
```

| `status` | 下一步 |
| --- | --- |
| `in_progress` | 等待数秒后继续查询；`progress` 始终存在，范围 0 到 100 |
| `completed` | 使用 `output.url` 或 `/v1/videos/{id}/content` 下载 MP4，仍需 API Key |
| `failed` | 已结束但没有输出文件，停止轮询；`error` 始终存在，上游没有给出原因时 message 为「视频生成失败，上游未说明原因」 |

完成的查询响应示例：

```json
{
  "id": "video_abc123",
  "object": "video",
  "status": "completed",
  "model": "veo-3.1",
  "created_at": 1760000000,
  "seconds": "8",
  "progress": 100,
  "output": {
    "file_id": "file_example",
    "mime_type": "video/mp4",
    "url": "/v1/videos/video_abc123/content"
  }
}
```

`status=failed` 时 `error` 始终存在。第三方与 MiniMax 通常会给 `error.code` / `error.message`；Flow 可能只返回失败状态，此时网关补 `error.message`：「视频生成失败，上游未说明原因」。例如：

```json
{
  "id": "video_abc123",
  "object": "video",
  "status": "failed",
  "model": "veo-3.1",
  "created_at": 1760000000,
  "progress": 0,
  "error": {
    "code": "content_policy",
    "message": "提示词违反内容策略"
  }
}
```

`error.code` 是机器可读的错误码（如 `content_policy`、`quota_exceeded`），上游没有给时缺省；`error.message` 是面向人的说明。

下载成功返回视频二进制。未完成或没有输出文件时返回 `409`；无效的生成参数返回 `400`；上游调用失败返回 `502`；上游限流、配额不足或可用账户均在冷却时返回 `429`，错误类型为 `rate_limit_error`。

上游的状态取值各家略有出入：进行中是 `queued` / `in_progress` / `running` / `processing`，完成是 `completed` / `succeeded` / `success`，失败是 `failed` / `error` / `cancelled`。网关把这些统一成本页的 `in_progress` / `completed` / `failed`；上游只给了成品 URL 而没写状态时按完成处理，状态缺失且没有 URL 时按进行中处理（宁可多轮询一次，也不把在跑的任务误报成完成）。

## Google Flow 公开模型

Flow 公开目录只列出三个视频家族模型：

| 类型 | 公开模型 |
| --- | --- |
| Veo 3.1 | `veo-3.1` |
| Omni | `omni-1.1`、`omni-1.2` |

`veo-3.1` 用 `quality` 选 `lite` / `fast` / `quality`，用 `mode` 选文生、图生或首尾帧；Omni 没有档位。旧的带档位、生成方式、画幅或时长后缀的 ID（如 `veo-3.1-fast-i2v-8s-portrait`）仍可作为别名解析，但不再出现在目录中。Flow 的画幅只支持 `16:9` / `9:16` / `1:1`（含 landscape / portrait / square）。Flow 的视频能力元数据不再声明 `extend`；`veo-3.1` 的参考图上限为 2 张。

## AI Studio 视频

AI Studio 使用实时目录中的 Veo 模型 ID。支持文生视频，以及用 `data:image/...;base64,...` 首帧的图生视频；不接受 HTTP(S) 首帧，也不支持首尾帧。分辨率优先读 `resolution`，为空时才回退到 `size`，两者都没有时默认 `720p`。省略时长时由 AI Studio 一侧使用默认值。

## Gemini Interactions（官方 API）

配置 `gemini_api`（`api_key` 或 `access_token`）后，`gemini-omni-1.2-flash` 与兼容别名 `gemini-omni-1.1-flash` 会通过官方 Gemini Interactions API（`POST /v1beta/interactions`）生成视频；1.1 的请求自 2026-12-03 起由 Google 自动转到 1.2。这个引擎不占账号池，也不需要浏览器或打码。

```bash
curl http://localhost:8800/v1/videos \
  -H 'Authorization: Bearer sk-xxxxxxxx' \
  -H 'Content-Type: application/json' \
  -d '{
    "model": "gemini-omni-1.2-flash",
    "prompt": "A marble rolling on a chain-reaction track, continuous smooth shot.",
    "mode": "text_to_video",
    "seconds": 8,
    "aspect_ratio": "16:9",
    "resolution": "720p"
  }'
```

支持：

- `mode`: `text_to_video`、`image_to_video`（1 张首帧或首尾帧插值）、`extend`（需提供 `video` 源 URL 或 data URI）
- `images`: `first_frame` / `last_frame` / `reference`，http(s) URL 或 `data:image/...;base64,...`
- `aspect_ratio`: `16:9`、`9:16`；`resolution`: `360p` / `720p` / `1080p` / `4k`；`seconds`: 3–15 秒（首尾帧插值与续写为 3–10 秒）
- 原生带音频；`negative_prompt`、`seed`、`audio` 参数官方不支持，会被忽略

网关以 `background=true` 提交并用 `GET /v1beta/interactions/{id}` 轮询；内嵌 MP4 在首次轮询时落盘到 `data/gemini_interactions_videos/`，`GET /v1/videos/{id}/content` 返回缓存的视频。大视频可能改由 URI 交付，下载时由网关代理获取。

## 声明第三方视频模型

第三方供应商（管理台里填 `base_url` + `api_key` 的账号）如果提供 OpenAI 兼容视频接口（`POST /v1/videos` → `GET /v1/videos/{id}` → `/content`），同样走本页三条路由。上游的字段名差异（`id` / `task_id`、`status` / `state`）由网关兜住。

MiniMax H3 系列（`MiniMax-H3`、`MiniMax-H3-Highspeed`、`MiniMax-H3-Lite`、`MiniMax-H3-Max`）在 `base_url` 为 `minimax.io` / `minimaxi.com` 时自动走 MiniMax 原生 `/v2/video_generation` 协议，任务 ID 在网关内部带 `minimax:` 前缀，调用方原样轮询即可。其他域名上的同名模型仍按 OpenAI 兼容视频协议处理。

第三方供应商常常不提供 `/v1/models` 目录，或目录里没有这个模型 ID。这时需要在管理台或配置文件里显式声明它是视频模型，否则它会被当成对话模型：

```yaml
routing:
  model_kinds:
    sora-2: video
    kling-v2: video
    MiniMax-H3: video
```

或管理台 `PATCH /admin/api/models/sora-2` 带 `{"kind": "video"}`，详见[模型与状态](/api/models#声明模型用途kind)。声明之后，这个模型走 `POST /v1/videos`，再往 `/v1/chat/completions` 发会被拒（`400 unsupported_endpoint`）。

轮询与下载会回到当初提交任务的那个账号：同一个模型可能被多家供应商声明，提交用哪家，下载就得回哪家。这个绑定记在网关的 `video_operations` 表里，网关重启后仍然认得。
