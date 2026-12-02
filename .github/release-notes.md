v0.3.32 加固 MiniMax H3 原生视频边界处理，并同步媒体路由与视频文档。

- **MiniMax 域名识别**：原生 `/v2/video_generation` 仅对 `minimax.io`、`minimaxi.com` 及其子域启用；解析 URL host 并忽略末尾根点，路径伪装、userinfo 伪装和相似域名不再误命中。
- **MiniMax 参数归一**：画幅支持 `landscape`、`portrait`、`square` 与常见比例；分辨率同时接受 `resolution` / `size`，识别 `1920x1080`、`1080p` 等写法，宽高任一非正值时回退 `768P`。
- **MiniMax 错误与首帧**：提交、查询都检查 `base_resp.status_code` 并给出明确错误；任务成功但缺少成品地址时标为 `failed` 与 `missing_output`。首帧取第一张有效参考图；测试补充了上述边界。
- **路由文档校正**：README、简介与配置示例同步当前媒体路由语义：第三方 Key、MiniMax H3 和 Flow Music 可按目录或用途声明接单，无人认领时才回退 AI Studio；音乐模型支持 chat 与音乐端点，视频模型继续走 `/v1/videos`。
- **OpenAPI/文档示例**：失败任务示例补充始终存在的 `progress: 0`，与视频协议保持一致。

升级说明：本版没有新增数据库迁移，可直接从 `v0.3.31` 升级。升级前建议照常备份数据库；MiniMax H3 模型若不在上游目录中，请继续在管理台或 `routing.model_kinds` 声明为 `video`。

本次 `v0.3.32` 发布包包含上述全部改动。容器镜像：ghcr.io/plunjoin/web2api:v0.3.32、ghcr.io/plunjoin/web2api:0.3.32、ghcr.io/plunjoin/web2api:latest；支持 linux/amd64、linux/arm64、linux/arm/v7。

提供 Windows、Linux、macOS 共 7 个平台发布包和 SHA256SUMS。
