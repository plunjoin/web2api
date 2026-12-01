v0.3.29 新增模型用途声明与通用视频协议，统一引擎命名，并折叠 Flow 图片/视频目录。

- **模型用途声明**：新增 `routing.model_kinds` 配置与 `PATCH /admin/api/models/{model}` 的 `kind` 字段，可按模型名声明 `chat`、`image`、`video`、`music`、`speech`、`embedding`、`other`，支持精确名与结尾通配。第三方供应商的 `sora`、`kling` 等模型名猜不出用途时，不再被误当成对话模型；管理台声明优先于配置文件。用途解析顺序统一为：上游能力标记 > 显式声明 > 关键词推断。
- **通用视频协议**：`/v1/videos` 的「提交 → 轮询 → 下载」不再只认 AI Studio 与 Google Flow。第三方 Key 的视频模型按 OpenAI 视频接口形状接入（`POST /v1/videos` → `GET /v1/videos/{id}` → `/content`），兼容 `id`/`task_id`、`status`/`state` 等字段差异，尺寸与时长同时接受多种写法。
- **视频任务归属持久化**：新增 `video_operations` 表，提交时记下任务属于哪家引擎、哪个账号，成品文件 ID 与引擎绑定细节一并落库。轮询与下载按归属表精确回原引擎/账号，网关重启后仍能继续；表建立前的旧任务继续走兜底探测。
- **视频选路与错误语义**：视频请求按目录归属、供应商顺序与路由组依次提交，上一家失败再换下一家；显式声明为视频的模型也会走 `/v1/videos`。模型下架、模型不存在、端点不匹配分别返回 `404 model_unavailable`、`404 model_not_found`、`400 unsupported_endpoint`，不再一律包装成 `502`。
- **引擎命名统一**：引擎 A/B 改用真实名称 Gemini Web（`gemini.google.com`）与 AI Studio（`aistudio.google.com`）。配置键改为 `engine_geminiweb` / `engine_aistudio`，`/health` 状态字段同步为 `engine_geminiweb` / `engine_aistudio`；旧配置键仍可读取，老配置无需立即修改。
- **Flow 图片目录折叠**：公开目录只保留 `gemini-3.1-flash-image` 与 `gemini-3.1-flash-lite-image` 两个基础模型，画幅用 `aspect_ratio`、分辨率用 `image_size`。旧后缀 ID 仍是别名；显式传 `512` 或 `1K` 时不再自动放大。
- **Flow 视频目录折叠**：公开目录折叠为 13 个基础型号（Veo 3.1、Omni、i2v、r2v、extend），时长用 `seconds`（别名 `duration_seconds` / `duration`），画幅用 `aspect_ratio`（别名 `aspectRatio`）。参数会映射到正确的上游 ModelKey，省略时长时不再强制写成 4 秒；旧后缀 ID 仍兼容，图生/首尾帧可通过 `image_urls` 传参考图。
- **对话选路修正**：实时目录声明的完整模型 ID 优先于名字关键词，`omni1.2` 这类模型会按供应商顺序和路由组转发，不再被零账号的 AI Studio 拦截；只有无人认领的视频名字才会在 chat 媒体引擎就绪时兜底。
- **Flow 稳定性与工具**：完善 reCAPTCHA / CDP 与错误冷却；新增 Flow Cookie 导入、刷新及 `flowprobe`、`recaptcha-diag`、`token-diag` 诊断工具。同步更新 README、OpenAPI 与 `docs/api` 文档。

升级说明：本版会自动迁移数据库，新增 `video_operations` 表与 `model_settings.kind` 列，无需手工迁移。升级前建议照常备份数据库。升级后请在管理台重新获取模型并批量检查，以刷新 Flow 折叠后的公开目录；第三方视频模型建议在管理台声明用途。此前已在跑的视频任务仍可轮询/下载，升级后的新任务按归属表精确定位。

本次 `v0.3.29` 发布包已重新构建，包含上述全部改动；此前下载过旧包的请重新下载。容器镜像：ghcr.io/plunjoin/web2api:v0.3.29、ghcr.io/plunjoin/web2api:0.3.29、ghcr.io/plunjoin/web2api:latest；支持 linux/amd64、linux/arm64、linux/arm/v7。

提供 Windows、Linux、macOS 共 7 个平台发布包和 SHA256SUMS。
