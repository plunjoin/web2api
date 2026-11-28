v0.3.27 过滤 Google OpenAI 兼容目录中仅支持 Interactions API 的智能体条目。

- **模型目录过滤**：刷新 OpenAI 兼容上游的 `/v1/models` 时跳过 `antigravity-preview-*` 与 `deep-research-*` 条目，避免管理台探测或下游选模触发“This model only supports Interactions API”400。
- **缓存与返回一致**：过滤结果同时写入模型缓存并作为刷新返回值返回；带 `models/` 前缀或大小写差异的 ID 也能正确识别。
- **回归测试**：新增 HTTP 模拟测试，覆盖 Interactions-only 条目过滤、缓存结果与普通模型保留。

升级说明：本版无需数据库迁移，拉取 `v0.3.27` 镜像或重新下载发布包后重启即可。升级前建议照常备份数据库。

容器镜像：ghcr.io/plunjoin/web2api:v0.3.27、ghcr.io/plunjoin/web2api:0.3.27、ghcr.io/plunjoin/web2api:latest；支持 linux/amd64、linux/arm64、linux/arm/v7。

提供 Windows、Linux、macOS 共 7 个平台发布包和 SHA256SUMS。
