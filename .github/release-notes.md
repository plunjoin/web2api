v0.3.26 移除 Antigravity 引擎，并收紧公开模型目录的暴露面。

- **移除 Antigravity**：删除引擎实现、账号池、OAuth 授权、凭据更新、路由与客户端、配置项及管理台入口；旧配置中的 `engines.antigravity` 会被忽略。
- **旧账号保留**：数据库中的 Antigravity 账号记录不会自动删除，但升级后不再加载或参与路由，可按需在管理台清理。
- **模型目录按 Key 过滤**：`GET /v1/models` 只返回当前 API Key 白名单内的模型；未配置白名单时仍返回全部可用模型，鉴权关闭时保持全量目录。
- **隐藏内部引擎归属**：公开模型目录移除 `engine` 字段，模型 ID、展示名、可用状态与用途保持不变，避免向下游泄露内部路由拓扑。
- **接口文档**：公开 OpenAPI 的 `Model` schema 同步移除 `engine` 枚举，并补充 Key 白名单过滤说明。
- **管理台资源**：移除 Antigravity 添加账号、凭据更新、供应商分组与命令面板入口，并重建内嵌前端资源。

升级说明：本版无需数据库迁移，拉取 `v0.3.26` 镜像或重新下载发布包后重启即可。升级前建议备份数据库；若客户端依赖 `/v1/models` 中的 `engine` 字段，请改为按模型 ID 匹配。原有 API Key 模型白名单继续生效。

容器镜像：ghcr.io/plunjoin/web2api:v0.3.26、ghcr.io/plunjoin/web2api:0.3.26、ghcr.io/plunjoin/web2api:latest；支持 linux/amd64、linux/arm64、linux/arm/v7。

提供 Windows、Linux、macOS 共 7 个平台发布包和 SHA256SUMS。
