# 音乐生成（统一规范）

所有音乐生成接口共用**一套请求字段与一套响应结构**，基准是 Flow Music（Lyria）的规范。无论底层是 Flow Music、AI Studio 原生、AI Studio upstream 还是第三方 OpenAI 兼容上游，调用方看到的形状完全一样。

| 端点 | 说明 |
| --- | --- |
| `POST /v1/music/generations` | 音乐生成统一接口 |
| `POST /v1/audio/generations` | 同一个处理器的别名，响应结构完全一致 |
| `POST /v1/chat/completions` | 选音乐模型时的聊天入口，音频在 `choices[0].message.content` 的 Markdown 媒体里 |

> `POST /v1/audio/speech` 是**文本转语音**，与音乐生成是不同能力，不要混用。

## 请求

```json
{
  "model": "lyria-3.5",
  "prompt": "lofi piano, 90 bpm",
  "lyrics": "今天也要好好吃饭",
  "duration": 90,
  "bpm": 90,
  "seed": 7,
  "title": "雾中的森林",
  "ghostwriter": "standard"
}
```

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `model` | string | 是 | 模型 ID，取 `GET /v1/models` 里的音乐模型。`models/` 前缀会被剥掉 |
| `prompt` | string | 是 | 风格描述。也接受 `sound` / `sound_prompt` / `style` / `input` / `messages`（取最后一条 user 消息），优先级依次递减 |
| `instrumental` | bool | 否 | 纯音乐（无人声）。不传时按歌词推断：有歌词就是人声歌，没有歌词就是纯音乐。显式传 `true` 时忽略 `lyrics`，并在 `warnings` 里提示 |
| `lyrics` | string | 否 | 歌词文本 |
| `duration` | number \| string | 否 | 时长。接受 `90`、`"90"`、`"1:30"`、`"auto"`，以及别名 `seconds` / `duration_seconds` / `length_s`。有效范围 60–180 秒，超出截断到边界并在 `warnings` 里说明。传 `0` 或 `"auto"` 表示时长由上游决定 |
| `bpm` | int | 否 | 1–999，超范围返回 400。没有独立 BPM 字段的上游按 `"<prompt>, <bpm> bpm"` 拼进风格描述，各家听感差异被抹平 |
| `seed` | int | 否 | 0–2^53-1，超范围返回 400。不传则每次结果不同 |
| `title` | string | 否 | 曲目标题，默认 `Untitled` |
| `ghostwriter` | string | 否 | 词曲档位：`standard`（默认）或 `pro`，其他值返回 400 |
| `response_format` | string \| object | 否 | 空或 `json` 返回 JSON；`mp3` / `wav` / `m4a` / `audio` / `binary` 直接返回音频字节。也接受 `{"type":"audio"}` |

参数校验只有一处（`engine.ParseMusicRequest`），所有音乐入口对同一份请求体的判断完全一致。

## 响应

```json
{
  "created": 1760000000,
  "model": "lyria-3.5",
  "data": [
    {
      "index": 0,
      "variant": "A",
      "clip_id": "…",
      "title": "雾中的森林",
      "url": "https://…/a.m4a",
      "mime_type": "audio/mp4",
      "duration": 90,
      "lyrics": "…",
      "text": "…",
      "has_vocals": true
    },
    {
      "index": 1,
      "variant": "B",
      "clip_id": "…",
      "title": "雾中的森林",
      "url": "https://…/b.m4a",
      "mime_type": "audio/mp4",
      "duration": 90,
      "lyrics": "…",
      "text": "…",
      "has_vocals": true
    }
  ],
  "usage": {"prompt_tokens": 12, "completion_tokens": 0, "total_tokens": 12, "estimated": true},
  "warnings": [],
  "music": {
    "selected_model": "lyria-3.5",
    "sound_prompt": "lofi piano, 90 bpm",
    "lyrics_text": "今天也要好好吃饭\n[End - 1:30]",
    "instrumental": false,
    "duration_seconds": 90,
    "bpm": 90,
    "seed": 7,
    "ghostwriter": "standard"
  }
}
```

### `data[]`

每一项是一首歌，字段都可缺省（缺的就是上游没给）：

| 字段 | 说明 |
| --- | --- |
| `index` | 序号，**由网关按顺序从 0 重新编号**（不采信上游的编号） |
| `variant` | 版本标识，大写。一次生成出 A/B 两版时是 `"A"` / `"B"`，只有一版时缺省 |
| `clip_id` / `operation_id` | 上游的成品 ID / 生成任务 ID |
| `title` | 曲目标题 |
| `url` | 音频直链（可下载） |
| `b64_json` | 内联音频的 Base64（上游只给字节时用） |
| `mime_type` | 音频类型（`audio/mp4`、`audio/wav`、`audio/mpeg`…） |
| `audio_url` | 音频直链（与 `url` 同义，对齐 Flow Music 的字段名） |
| `wav_url` | WAV 直链（上游提供时才有） |
| `image_url` | 封面图地址（上游提供时才有） |
| `duration` | 时长（秒） |
| `lyrics` / `text` | 歌词文本（同值） |
| `has_vocals` | 是否含人声 |
| `created_at` | 上游给出的创建时间 |

### `music`

生成元信息，回显**实际生效**的内容：`selected_model` 是真正接单的上游模型，`sound_prompt` / `lyrics_text` 是实际生效的风格描述与歌词，`duration_seconds` / `bpm` / `seed` 是实际使用的参数，`auto_duration` 表示时长由上游决定，`a_b_test_id` 是上游的 A/B 批次 ID。

### `warnings`

只在有提示时出现，例如时长被截断、上游只返回了一个版本、某个版本失败（另一首仍然返回）。

## 二进制响应

`response_format` 设成 `mp3` / `wav` / `m4a` / `audio` / `binary` 时，响应体直接是音频字节，`Content-Type` 是对应的音频类型。一共产出了几首看响应头 `X-Web2api-Music-Clip-Count`。二进制响应只给第一首。

```bash
curl http://localhost:8800/v1/music/generations \
  -H 'Authorization: Bearer sk-xxxxxxxx' \
  -H 'Content-Type: application/json' \
  -d '{"model":"lyria-3.5","prompt":"lofi piano","response_format":"mp3"}' \
  -o music.mp3
```

## Chat 入口

音乐模型也能走 `POST /v1/chat/completions`。这时返回聊天 JSON，音频在 `choices[0].message.content` 的 Markdown 媒体里（可能是 `data:` URI，也可能是直链），调用方自己按媒体链接取。

Chat 入口只取最后一条 user 消息当 prompt，按纯音乐、60 秒生成；需要精确控制歌词、时长、BPM、种子时请用 `/v1/music/generations`。

## 选路

同一个端点内部按下面的顺序找承接方，前一个不接单才走下一个：

| 顺序 | 路径 | 适用 |
| --- | --- | --- |
| 0 | 引擎原生生成 | Flow Music（`flowmusic-*`）：一次返回 A/B 两首，支持 `bpm` / `seed` / 精确时长 |
| 1 | 类型化的统一生成 | AI Studio 原生 / AI Studio upstream / custom 第三方 Key |
| 2 | 原始透传 | 第三方上游自己实现了 `/v1/music/generations` |
| 3 | Chat 兜底 | 音乐模型在对话协议里以媒体事件返回音频 |

上游失败时不会退到下一条路径重试，避免一次请求生成多份、重复扣积分。

## 错误

| HTTP | 场景 |
| --- | --- |
| 400 | 参数不合法（缺 prompt、`bpm` / `seed` / `duration` 超范围、`ghostwriter` 非法） |
| 401 | API Key 无效 |
| 404 | 模型不存在（`model_not_found`）或已下架（`model_unavailable`） |
| 429 | 上游限流或配额不足 |
| 502 | 上游音乐生成失败 |
| 503 | 没有可用账号 |
| 504 | 超时 |

上游自己返回的状态码会原样透出，不会一律说成 502。

## 各供应商的差异

统一规范之外的部分由供应商决定：

- **Flow Music**（`flowmusic-*`）：一次生成 A/B 两首；支持 `bpm`、`seed`、精确时长。账号导入与实现细节见[Flow Music 音乐生成](/api/flowmusic)。
- **AI Studio 原生 / upstream**：Lyria 走对话协议的 AUDIO 模态，一般只有一首；`bpm` / `seed` 会被拼进风格描述。
- **第三方 OpenAI 兼容上游**：若上游自己实现了 `/v1/music/generations` 则原样透传其响应（可能不含 `music` 元信息）。

模型目录与用途分类见[模型与状态](/api/models)。
