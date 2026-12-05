v0.3.35 新增 Gemini Interactions 官方视频引擎，并修正 Flow 文生视频会话协议。

- **Gemini Omni 视频**：配置 `gemini_api` 后，`gemini-omni-1.2-flash` 与兼容别名 `gemini-omni-1.1-flash` 可通过 `/v1/videos` 生成视频，复用官方 Key / Token / 代理且不占网页账号池；1.1 请求自 2026-12-03 起由 Google 自动转到 1.2。
- **Interactions 协议**：网关以 `background=true` 提交并轮询 `GET /v1beta/interactions/{id}`，内嵌 MP4 落盘后由 `/v1/videos/{id}/content` 返回；支持文生视频、首帧/首尾帧插值、参考图与视频续写，并代理 URI 交付的大视频。
- **Flow 会话修正**：文生视频 metadata 改用独立大写 UUID，数字 `f.sid` 只留在 URL 参数；默认与 720p 不再写入分辨率槽；提交响应只在 UUID 任务记录中提取 operation ID，避免把提示词标题当成任务 ID。
- **文档同步**：更新配置示例、视频 API 文档与分辨率说明，补充 Interactions 请求示例、支持参数与缓存行为。

升级说明：本版没有新增数据库迁移，可直接从 `v0.3.34` 升级。升级前建议照常备份数据库。使用 Omni 视频模型前需在 `gemini_api` 填入 `api_key` 或 `access_token`。

本次 `v0.3.35` 发布包包含上述全部改动。容器镜像：ghcr.io/plunjoin/web2api:v0.3.35、ghcr.io/plunjoin/web2api:0.3.35、ghcr.io/plunjoin/web2api:latest；支持 linux/amd64、linux/arm64、linux/arm/v7。

提供 Windows、Linux、macOS 共 7 个平台发布包和 SHA256SUMS。
