# 多模态透传

多模态透传按两级路由：

1. **按模型路由（优先）**：请求体 `model` 命中订阅/custom 引擎目录时，转发到拥有该模型的第三方 Key 上游（OpenAI 兼容）。原生模式下即可使用，例如把 Google AI Studio 的 API Key 作为 custom 账号添加后，`/v1/embeddings` 可直接调用 `gemini-embedding-*`。目录匹配对 `models/` 前缀宽松（Google 目录 id 带前缀，裸名同样命中）。
2. **AI Studio upstream 模式回退**：模型未命中目录时，在 `mode: upstream` 且 `passthrough: true` 时透传到配置的 OpenAI 兼容上游。对应上游必须实现这些端点：

| 路径 | 用途 |
| --- | --- |
| `POST /v1/images/generations` | 图片生成，详见[图片生成](/api/images) |
| `POST /v1/images/*` | 其他上游图片端点 |
| `/v1/videos/*` | 未被标准视频路由占用的上游视频路径 |
| `POST /v1/audio/speech` | 文本转语音，详见[音频生成](/api/audio) |
| `POST /v1/audio/*` | 其他上游音频端点 |
| `POST /v1/music/generations` | 音乐生成（Lyria 等），**所有供应商共用同一套请求字段与响应结构**，见[音乐生成（统一规范）](/api/music)；Flow Music 模型（`flowmusic-*`）由网关原生生成，一次返回 A/B 两首，见 [Flow Music 音乐生成](/api/flowmusic) |
| `POST /v1/files/*` | 文件上传和处理 |
| `POST /v1/embeddings/*` | Embedding 请求 |

音乐模型（Lyria 等）支持 **`/v1/chat/completions` 与 `/v1/music/generations` 双向互通**：
- 调用 `/v1/chat/completions` 时，网关自动适配底层引擎（AI Studio `native`、Custom 的 Gemini API Key 或第三方音乐端点），将生成的音频以 `![media](data:audio/mpeg;base64,...)` 写入对话响应；
- 调用 `POST /v1/music/generations` 时，若上游无原生音乐透传端点，网关会自动转为内部生成并提取音频返回。这条路径的请求字段与响应结构是**音乐生成统一规范**，Flow Music、AI Studio 原生、upstream、第三方上游完全一致，见[音乐生成（统一规范）](/api/music)。
视频模型为异步长任务，请走专用端点 `/v1/videos`，直接发到 `/v1/chat/completions`（非 AI Studio `native`）会返回 `400 unsupported_endpoint`。

透传请求仍然使用 `Authorization: Bearer sk-...`。JSON 请求使用 `Content-Type: application/json`，二进制内容使用 `application/octet-stream`。路径和请求体字段由对应上游协议决定，使用前请确认配置中的 `mode: upstream`（按模型路由不受此限制）。

## 透传范围与 Gemini 官方参数

上述专用路径保留原始请求体；`/v1/chat/completions` 会重新组装固定聊天字段，即使启用 passthrough 也不会原样转发 tools、response_format、generation_config 等额外字段。消息级工具元数据也会丢失。聊天可传字段见[聊天补全](/api/chat)。

新增[官方 Gemini 后端](/api/gemini-official)，独立配置 gemini_api 后可使用 `/v1/interactions`、`/v1beta/interactions`、`/upload/v1beta/files`。该后端保留官方协议、处理 SDK 鉴权和断点上传，并直接刷新官方 SSE。直接把 Google 官方地址设为 OpenAI upstream base_url 不能完成这种转换；需要上游自行提供兼容端点。

原生协议内部的上传 / Drive 引用能力不代表网关已实现官方 Files API。官方 data / uri 输入、Files 生命周期、交互存储、工具和后台回调的参数说明见[Gemini 参数与差距](/api/gemini)及[中文参考详解](/api/gemini-reference)。

`POST /v1/videos`、`GET /v1/videos/{id}`、`GET /v1/videos/{id}/content` 是统一的视频长任务路由，不依赖 upstream 透传：模型命中 AI Studio native、Google Flow、第三方 Key（含 MiniMax 原生协议）的视频适配时，由对应引擎提交、轮询和下载；模型无人声明或目标引擎不支持视频时返回明确的 404 / 400，而不是把长任务静默转发到通用透传通道。

默认 native 模式的图片/音频生成使用 `/v1/chat/completions`；图片/音频专用透传路径在该模式下且模型未命中 custom 目录时返回 `502`。透传只替换为服务端配置的上游认证，保留请求方法、路径、Content-Type 和请求体，以及上游响应状态、响应头和正文；字段支持范围及默认值由上游决定。
