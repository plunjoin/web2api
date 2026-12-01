# 模型与状态

## `GET /v1/models`

返回当前账号池聚合出的模型目录：

```bash
curl http://localhost:8800/v1/models \
  -H 'Authorization: Bearer sk-xxxxxxxx'
```

响应示例：

```json
{
  "object": "list",
  "data": [
    {
      "id": "gemini-2.5-flash",
      "object": "model",
      "display_name": "Gemini 2.5 Flash",
      "available": true
    }
  ]
}
```

`available` 表示当前至少有一个可用账号；`display_name` 是展示名，`kind` 为用途分类（chat、image、video、music、speech、embedding、other），`free` 表示不计套餐积分，`rate` 为积分倍率。模型目录会在账号状态变化后刷新。

目录只返回模型 ID、用途、可用状态和计费信息，不返回视频参数能力（支持的 `mode`、`quality`、时长、画幅等）。视频参数由承接的引擎或上游校验，详见[视频任务](/api/videos)。

## 声明模型用途（kind）

网关平时按模型名里的关键词猜用途：`veo` / `video` / `omni` 猜成视频，`imagen` / `image` 猜成图片，其余当对话。第三方供应商的模型名不一定带这些字样（sora、kling 之类），猜不中就会被当成对话模型——视频请求打到 `/v1/chat/completions`，而不是走 `/v1/videos`。

显式声明用途后，声明优先于猜测：

| 声明位置 | 写法 |
| --- | --- |
| 配置文件 | `routing.model_kinds`：`{"sora-2": "video", "kling-v2": "video"}` |
| 管理台 | `PATCH /admin/api/models/{model}`，body 带 `kind` |

配置文件里的 `model_kinds` 支持精确名与结尾通配（`"sora*"` 匹配所有 sora 前缀），多个声明同时命中时取最长的那个；管理台里改过的声明优先于配置文件。

管理台接口（需要管理员 JWT）：

```bash
curl http://localhost:8800/admin/api/models/sora-2 \
  -X PATCH \
  -H 'Authorization: Bearer <管理员 JWT>' \
  -H 'Content-Type: application/json' \
  -d '{"kind": "video"}'
```

`kind` 可选值：`chat`、`image`、`video`、`music`、`speech`、`embedding`、`other`。`enabled` 与 `kind` 都是可选的：只传 `enabled` 是单纯上下架，只传 `kind` 是声明用途，两个都传就一起改。传空字符串取消声明，回到按关键词猜。

`GET /admin/api/models` 的响应里，`kind` 是当前生效的用途，`declared_kind` 是管理员显式声明的那一份（没声明时为空，此时 `kind` 是按名字猜出来的结果）。

声明成 `video` 之后，该模型走 `POST /v1/videos`；再往 `/v1/chat/completions` 发会返回 `400 unsupported_endpoint`，提示改走视频端点。

## `GET /health`

健康检查不需要 Key：

```json
{
  "status": "ok",
  "uptime": "2h31m",
  "engine_geminiweb": true,
  "engine_aistudio": true
}
```

## `GET /v1/accounts`

需要 Key，返回引擎和账号池的汇总状态，适合运维面板查看。它不会返回账号 Cookie 或登录凭据。
