v0.3.31 统一视频长任务协议，接入第三方 OpenAI 兼容视频与 MiniMax H3，修正图片透传与 AI Studio 首帧处理。

- **统一视频协议**：`/v1/videos` 的创建、轮询和下载对 AI Studio、Google Flow、第三方 OpenAI 兼容上游与 MiniMax 使用同一套请求/响应字段。`mode`、`quality`、`images`、`progress`、`error` 与 `VideoCapabilities` 语义统一；生成方式不再编码进模型 ID，图生视频需要显式传 `mode: "image_to_video"`。当前没有内置引擎消费源视频，`mode=extend` 或非空 `video` 会直接返回 `400 unsupported_parameter`，Flow 的旧 `-extend` 别名也同样拒绝，不会静默按文生视频处理。
- **第三方视频与 MiniMax H3**：第三方 Key 的视频模型按 OpenAI 视频接口形状接入（`POST /v1/videos` → `GET /v1/videos/{id}` → `/content`），兼容 `id`/`task_id`、`status`/`state` 等字段差异。`MiniMax-H3` 系列在 `base_url` 为 `minimax.io` / `minimaxi.com` 时自动走原生 `/v2/video_generation`，按 URL host 精确识别并检查 `base_resp.status_code`，任务成功但缺少成品地址时返回明确失败原因；内部任务 ID 带 `minimax:` 前缀，调用方仍用原 ID 轮询。自定义供应商会合并上游目录与手填媒体模型。
- **Flow 视频目录折叠**：公开目录只保留 `veo-3.1`、`omni-1.1`、`omni-1.2` 三个家族模型，档位用 `quality`、生成方式用 `mode`、时长用 `seconds`、画幅用 `aspect_ratio`，具体上游 ModelKey 由参数解析。旧的带档位、生成方式、画幅或时长后缀的 ID 仍可作为别名；Flow 能力元数据不再声明 `extend`，`veo-3.1` 的参考图上限为 2 张。
- **任务进度与失败原因**：`progress` 固定为 0 到 100 的整数，创建响应为 0，不再作为可选字段省略。上游报告失败时任务写入 `status=failed`，轮询不再返回 Go 错误；`error` 始终存在，上游没有给出原因时网关补 `error.message`「视频生成失败，上游未说明原因」。同时修复 Flow 深层 operation ID 解析。
- **图片透传修复**：图片上游返回非 2xx 时原样保留状态码、响应头与正文，不再二次包装；上游 transport 失败时返回 `502`，便于客户端区分业务错误与网关连接错误。
- **AI Studio 首帧**：显式 `first_frame` 优先；没有显式首帧时，恰好一张无 role 参考图会作为首帧。首帧只接受 `data:image/...;base64,...`；HTTP(S)、非法 data URI 或转换失败返回 `400`，不再静默生成纯文本视频。
- **文档清理**：同步 README、OpenAPI 与 `docs/api` 的视频、Gemini、模型与透传说明，明确 `progress`、失败原因与续写限制；删除过时的 Magpie 架构对比文档。

升级说明：本版没有新增数据库迁移，可直接从 `v0.3.30` 升级。升级前建议照常备份数据库；如果从更早版本升级，请先遵循对应版本的迁移说明。第三方视频模型若不在上游目录中，请在管理台或 `routing.model_kinds` 声明为 `video`。

本次 `v0.3.31` 发布包包含上述全部改动。容器镜像：ghcr.io/plunjoin/web2api:v0.3.31、ghcr.io/plunjoin/web2api:0.3.31、ghcr.io/plunjoin/web2api:latest；支持 linux/amd64、linux/arm64、linux/arm/v7。

提供 Windows、Linux、macOS 共 7 个平台发布包和 SHA256SUMS。
