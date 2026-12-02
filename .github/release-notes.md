v0.3.33 统一音乐生成协议，让 Flow Music、AI Studio 与第三方音乐模型在网关内使用同一套请求与响应结构。

- **统一音乐契约**：新增供应商无关的音乐请求、片段、结果、响应与错误类型；参数解析收敛到一处，`prompt` 别名、`duration` 写法、BPM、种子、歌词与 `response_format` 在所有音乐入口保持一致。`data[].index` 由网关从 0 重新编号，`variant` 统一大写，响应增加 `music` 元信息。
- **音乐引擎接入**：Flow Music、AI Studio native、AI Studio upstream 与第三方 OpenAI 兼容音乐接口都接入统一契约。`/v1/music/generations`、`/v1/audio/generations` 与音乐模型的 `/v1/chat/completions` 共享同一处理链；JSON 与二进制音频响应同一套逻辑，Flow Music 的封面与警告信息在 Chat 路径中保留。
- **Flow Music 兼容**：保留上游封面等待与公开存储封面兜底，同时把 A/B 版本与生成参数映射到统一 `music` 元信息；`flowmusic-*` 仍一次返回两首，并支持封面晚到、单版本失败与自动重试。
- **媒体路由加固**：音乐与视频模型按目录或显式用途声明接单；AI Studio 视频首帧只接受 data URI，单张无 role 参考图可自动作为首帧，非法首帧直接返回 400，不再静默生成纯文本视频。
- **文档与测试**：新增统一音乐接口文档，同步 README、API 概览、音频、Flow Music 与透传说明；补充引擎、网关与 Provider 契约测试。

升级说明：本版没有新增数据库迁移，可直接从 `v0.3.32` 升级。升级前建议照常备份数据库；如果音乐模型不在上游目录中，请在管理台或 `routing.model_kinds` 声明为 `music`，视频模型继续声明为 `video`。

本次 `v0.3.33` 发布包包含上述全部改动。容器镜像：ghcr.io/plunjoin/web2api:v0.3.33、ghcr.io/plunjoin/web2api:0.3.33、ghcr.io/plunjoin/web2api:latest；支持 linux/amd64、linux/arm64、linux/arm/v7。

提供 Windows、Linux、macOS 共 7 个平台发布包和 SHA256SUMS。