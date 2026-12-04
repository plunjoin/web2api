v0.3.34 为 Flow 与 Flow Music 增加进程内空闲续期，避免闲置登录态过期。

- **空闲续期**：服务启动后按 `engines.flow.refresh_seconds` / `engines.flowmusic.refresh_seconds`（默认 1500 秒 / 25 分钟）刷新全部已启用账号。未配置时同样使用默认间隔。
- **Flow**：复用项目页引导与 Cookie 写回；页面仍有登录邮箱才写回，无变化则跳过，且不会用过期快照覆盖更新的库内凭据。失败只记账号状态，不走「立即检查」，不加冷却。
- **Flow Music**：复用既有 token 续期与写回；access_token 仍充足时不额外轮换。失败同样只更新状态，不走「立即检查」。

升级说明：本版没有新增数据库迁移，可直接从 `v0.3.33` 升级。升级前建议照常备份数据库。

本次 `v0.3.34` 发布包包含上述全部改动。容器镜像：ghcr.io/plunjoin/web2api:v0.3.34、ghcr.io/plunjoin/web2api:0.3.34、ghcr.io/plunjoin/web2api:latest；支持 linux/amd64、linux/arm64、linux/arm/v7。

提供 Windows、Linux、macOS 共 7 个平台发布包和 SHA256SUMS。
