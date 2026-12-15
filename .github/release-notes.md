v0.3.36 新增 Cursor 订阅引擎，并让兼容接口输出思考内容。

- **Cursor 订阅引擎**：管理台粘贴 access token 或用户 API key 即可加入账号池；API key 首次使用时兑换成 token，仅保存在内存中。走 agent API 直连，支持 HTTP/2 双向流与 HTTP/1.1 回退、独立账号池与代理、轮询/粘性/冷却、模型目录缓存、工具调用与账号凭据更新。
- **思考内容输出**：Chat Completions 的响应消息新增 `reasoning_content`，流式响应新增同名字段增量；首块思考计入首字耗时，供应商切换时已写出的思考不会与新供应商内容拼接。Responses 协议保持原行为。
- **管理台**：新增 Cursor 引擎标识、图标、添加弹窗与凭据更新入口，路由/账号分组顺序同步展示 Cursor；同时补齐 Cursor 配置、README 与文档说明。
- **上游修复**：包含已合入主分支的 Gemini Interactions 在 `resolution` 为空时回退使用 `size` 分辨率档位的修复。

升级说明：本版没有新增数据库迁移，可直接从 `v0.3.35` 升级。升级前建议照常备份数据库。Cursor 默认启用，旧配置缺少 `engines.cursor` 段时仍按启用处理；如需关闭，请显式设置 `engines.cursor.enabled: false`。

本次 `v0.3.36` 发布包包含上述全部改动。容器镜像：ghcr.io/plunjoin/web2api:v0.3.36、ghcr.io/plunjoin/web2api:0.3.36、ghcr.io/plunjoin/web2api:latest；支持 linux/amd64、linux/arm64、linux/arm/v7。

提供 Windows、Linux、macOS 共 7 个平台发布包和 SHA256SUMS。
