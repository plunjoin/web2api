package gateway

// 多模态文档以实际网关适配能力为准；透传示例需上游支持对应协议。
const mediaAPIOverview = `所有生成请求使用 Authorization: Bearer sk-...。先 GET /v1/models 获取实际可用的模型 ID；目录只返回 ID、用途和可用状态，不返回视频参数能力。示例模型只有出现在当前目录并具备生成额度时才能使用。

## 生成接口怎么选

| 用途 | 接口 |
| --- | --- |
| 图片生成 | POST /v1/images/generations；上游实现了该接口就原样透传，Flow / AI Studio native 则转成内部生成。也可用 POST /v1/chat/completions 选择图片模型 |
| 音频生成 | POST /v1/chat/completions 选择 TTS/音频模型；或 POST /v1/audio/speech 透传，需上游实现该接口 |
| 音乐生成 | POST /v1/music/generations（等价别名 POST /v1/audio/generations），所有供应商共用同一套请求字段与响应结构；也可 POST /v1/chat/completions 选择音乐模型 |
| 视频生成 | POST /v1/videos → GET /v1/videos/{id} → GET /v1/videos/{id}/content，所有视频模型通用（AI Studio native、Google Flow、第三方 OpenAI 兼容视频与 MiniMax），不依赖 upstream 透传 |

native 图片和音频生成返回聊天 JSON，媒体位于 choices[0].message.content 中的 Markdown 链接，通常是 data:MIME;base64,...。图片/音频专用透传接口直接保留上游的响应结构。

/v1/images/generations 两条路都通：目标上游自己实现了该接口就原样透传；没有实现（Google Flow 等只有生成能力的引擎）则转成内部生成调用，返回标准 {"created":…,"data":[{"b64_json":…}]} 结构。

/v1/docs 返回可导入 Postman、Insomnia 或 Swagger UI 的 OpenAPI 3.1 JSON，无需 API Key。下面每个生成接口均提供请求字段、示例及结果读取说明。`

// musicAPIDescription 是音乐生成统一接口的说明。
//
// 所有音乐入口共用这一套字段与结构，基准是 Flow Music（Lyria）的规范：
// 一次请求说清要生成什么（风格、歌词、时长、BPM、种子），
// 一次响应给出生成出来的歌（data[]，可能多首）。
const musicAPIDescription = `所有音乐生成接口共用一套请求字段与响应结构，基准是 Flow Music（Lyria）的规范。无论底层是 Flow Music、AI Studio 原生、AI Studio upstream 还是第三方 OpenAI 兼容上游，调用方看到的形状完全一样。

## 请求

` + "```json\n" + `{
  "model": "lyria-3.5",
  "prompt": "lofi piano, 90 bpm",
  "lyrics": "今天也要好好吃饭",
  "duration": 90,
  "bpm": 90,
  "seed": 7,
  "title": "雾中的森林",
  "ghostwriter": "standard"
}
` + "```\n" + `
model 必填，取 GET /v1/models 里的音乐模型 ID。prompt 是风格描述，必填；也可用 sound / sound_prompt / style / input / messages 代替（优先级依次递减），这样从 Chat 迁过来的调用方不用改代码。

instrumental 不传时按歌词推断：有歌词就是人声歌，没有歌词就是纯音乐；显式传 instrumental=true 时忽略 lyrics。

duration 接受 90、"90"、"1:30"、"auto"，也接受 seconds / duration_seconds / length_s 这几个别名。有效范围 60–180 秒，超出会截断到边界并在 warnings 里说明；传 0 或 "auto" 表示时长由上游决定。

bpm 是 1–999 的整数。没有独立 BPM 字段的上游按 "<prompt>, <bpm> bpm" 拼进风格描述，所以各家的听感差异被抹平。seed 是 0–2^53-1 的整数，不传则每次结果不同。

response_format 决定响应形态：空或 json 返回下面的 JSON；mp3 / wav / m4a / audio / binary 直接返回音频字节（Content-Type 为对应的音频类型），此时一共产出几首看响应头 X-Web2api-Music-Clip-Count。

## 响应

` + "```json\n" + `{
  "created": 1760000000,
  "model": "lyria-3.5",
  "data": [
    {"index": 0, "variant": "A", "clip_id": "...", "title": "雾中的森林", "url": "https://.../a.m4a", "duration": 90, "lyrics": "...", "has_vocals": true},
    {"index": 1, "variant": "B", "clip_id": "...", "title": "雾中的森林", "url": "https://.../b.m4a", "duration": 90, "lyrics": "...", "has_vocals": true}
  ],
  "usage": {"prompt_tokens": 12, "completion_tokens": 0, "total_tokens": 12, "estimated": true},
  "music": {"selected_model": "lyria-3.5", "sound_prompt": "lofi piano, 90 bpm", "lyrics_text": "...", "instrumental": false, "duration_seconds": 90, "bpm": 90, "seed": 7, "ghostwriter": "standard"}
}
` + "```\n" + `
data[] 每一项是一首歌。variant 标版本（一次生成出 A/B 两版时是 "A" / "B"，只有一版时缺省）。url 是音频直链，b64_json 是内联音频的 Base64（上游只给字节时用），mime_type 是音频类型。字段都可缺省：调用方按需取用，缺的就是上游没给。

music 是生成元信息，把「实际生效的」内容回显出来：selected_model 是真正接单的上游模型，sound_prompt / lyrics_text 是实际生效的风格描述与歌词，duration_seconds / bpm / seed 是实际使用的参数，auto_duration 表示时长由上游决定，a_b_test_id 是上游的 A/B 批次 ID。

## 调用示例

` + "```bash\n" + `curl http://localhost:8800/v1/music/generations \
  -H 'Authorization: Bearer sk-xxxxxxxx' \
  -H 'Content-Type: application/json' \
  -d '{"model":"lyria-3.5","prompt":"lofi piano","lyrics":"今天也要好好吃饭","duration":90,"bpm":90}' \
  -o music.json
` + "```\n" + `
POST /v1/audio/generations 是同一个接口的别名，返回结构完全一致。要字节就把 response_format 设成 mp3：

` + "```bash\n" + `curl http://localhost:8800/v1/music/generations \
  -H 'Authorization: Bearer sk-xxxxxxxx' \
  -H 'Content-Type: application/json' \
  -d '{"model":"lyria-3.5","prompt":"lofi piano","response_format":"mp3"}' \
  -o music.mp3
` + "```\n" + `
音乐模型也能走 POST /v1/chat/completions：这时返回聊天 JSON，音频在 choices[0].message.content 的 Markdown 媒体里（可能是 data URI，也可能是直链）。

参数问题返回 400（invalid_request_error），模型不存在或已下架返回 404（model_not_found / model_unavailable），上游限流返回 429，上游失败返回 502。上游自己返回的状态码会原样透出，不会一律说成 502。`

const nativeMediaDescription = `## 图片生成（AI Studio native）

选择 GET /v1/models 中的图片模型，例如 gemini-3.1-flash-image，在 messages 中描述图片。建议先使用 stream=false。

` + "```bash\n" + `curl http://localhost:8800/v1/chat/completions \
  -H 'Authorization: Bearer sk-xxxxxxxx' \
  -H 'Content-Type: application/json' \
  -d '{"model":"gemini-3.1-flash-image","messages":[{"role":"user","content":"生成一张被浓雾笼罩的森林图片，气氛阴森"}],"stream":false}'
` + "```\n" + `
结果在 choices[0].message.content，例如 ![media](data:image/png;base64,...)。提取括号内的 data URI，按逗号分隔 MIME 信息和 Base64 数据，解码后保存图片；也可能返回媒体 URL。

## 音频生成（AI Studio native）

选择实际目录中的 TTS/音频模型，例如 gemini-2.5-flash-preview-tts。底层会根据模型目录请求 AUDIO 输出；具体模型是否接受该请求仍由上游决定。

` + "```bash\n" + `curl http://localhost:8800/v1/chat/completions \
  -H 'Authorization: Bearer sk-xxxxxxxx' \
  -H 'Content-Type: application/json' \
  -d '{"model":"gemini-2.5-flash-preview-tts","messages":[{"role":"user","content":"请用平静的中文声音朗读：欢迎来到雾中的森林。"}],"stream":false}'
` + "```\n" + `
结果仍在 choices[0].message.content，例如 ![media](data:audio/pcm;rate=24000;base64,...)，实际 MIME 由上游返回。Base64 解码不会自动转换格式；原始 PCM 需要按返回的采样率等信息封装或转换后播放，不能仅改名为 mp3。

## 当前聊天适配参数

该接口接收 model、messages、stream、temperature、top_p、max_tokens、user，以及 image_size、aspect_ratio、resolution。user 仅解析，未进入生成请求，采样参数不保证每种私有 RPC 都编码。原生图片/音频输出模态由模型目录自动选择。

image_size 是图片输出边长，取值 512、1K、2K、4K。AI Studio 要求 K 大写；Flow 大小写均可。Flow 公开图片模型只有 gemini-3.1-flash-image 和 gemini-3.1-flash-lite-image，分辨率和画幅用 image_size、aspect_ratio，不必再按后缀选型号。旧的带后缀 ID 仍是别名；显式传 1K/512 表示不放大。图片请求需要足够大的 max_tokens；省略时本机曾返回 HTTP 200 且正文为空，max_tokens 2048 配 image_size 4K 返回过 image/jpeg、5504x3072。

resolution 是 Omni 视频分辨率，取值 360p、720p、1080p、4k，4k 的 k 小写。gemini-omni-1.1-flash 配 resolution 4k 返回过 video/mp4、h264、3840x2160。视频长任务不要用这个字段，改走 /v1/videos 的 resolution。

image_config、speech_config、response_modalities、voice、OpenAI 的 size、n 或 response_format 仍然不会设置生成参数。原生消息适配只提取文本，不能用 image_url 或 input_audio 完成参考图编辑、音频输入。

stream=true 时媒体链接也放在 choices[0].delta.content 中，需拼接分片后再提取完整链接。普通聊天仍使用同一接口；失败状态码见 responses。`

func addMediaAPIDocs(spec map[string]any) {
	paths := spec["paths"].(map[string]any)
	schemas := spec["components"].(map[string]any)["schemas"].(map[string]any)
	chat := paths["/v1/chat/completions"].(map[string]any)["post"].(map[string]any)
	chat["tags"] = []string{"聊天", "图片", "音频"}
	chat["summary"] = "聊天补全 / 原生图片和音频生成"
	chat["description"] = nativeMediaDescription
	chat["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["examples"] = map[string]any{
		"chat":    mediaExample("文本聊天", nativeMediaRequest("gemini-2.5-flash", "什么是号池？")),
		"image":   mediaExample("native 图片生成", nativeMediaRequest("gemini-3.1-flash-image", "生成一张被浓雾笼罩的森林图片，气氛阴森")),
		"image4k": mediaExample("4K 图片", map[string]any{"model": "gemini-nano-banana-2.1", "messages": []any{map[string]any{"role": "user", "content": "draw a simple red circle"}}, "image_size": "4K", "max_tokens": 2048}),
		"omni4k":  mediaExample("Omni 4k 视频", map[string]any{"model": "gemini-omni-1.1-flash", "messages": []any{map[string]any{"role": "user", "content": "a red circle moving once, 2 seconds"}}, "resolution": "4k"}),
		"audio":   mediaExample("native 音频生成", nativeMediaRequest("gemini-2.5-flash-preview-tts", "请用平静的中文声音朗读：欢迎来到雾中的森林。")),
	}
	chatResponse := chat["responses"].(map[string]any)["200"].(map[string]any)
	chatResponse["description"] = "stream=false 返回聊天 JSON；媒体在 choices[0].message.content。stream=true 返回 SSE，增量在 choices[0].delta.content，最后 data: [DONE]。"
	chatResponse["content"].(map[string]any)["application/json"].(map[string]any)["examples"] = map[string]any{
		"image": mediaExample("图片输出结构（Base64 已省略）", mediaChatResponse("gemini-3.1-flash-image", "![media](data:image/png;base64,<图片Base64>)")),
		"audio": mediaExample("音频输出结构（Base64 已省略）", mediaChatResponse("gemini-2.5-flash-preview-tts", "![media](data:audio/pcm;rate=24000;base64,<音频Base64>)")),
	}
	chatResponse["content"].(map[string]any)["text/event-stream"] = map[string]any{"schema": map[string]any{"type": "string"}, "example": "data: {\"choices\":[{\"delta\":{\"content\":\"你好\"}}]}\n\ndata: [DONE]\n\n"}
	chatProperties := schemas["ChatCompletionRequest"].(map[string]any)["properties"].(map[string]any)
	chatProperties["model"].(map[string]any)["description"] = "GET /v1/models 中的模型 ID。原生图片选择图片模型，音频选择 TTS/音频模型；模型可见不代表有剩余额度。"
	chatProperties["messages"].(map[string]any)["description"] = "至少一条消息。原生媒体生成用 user 角色的文本描述图片、朗读文本或音乐；当前原生适配只提取文本。"
	chatProperties["stream"].(map[string]any)["description"] = "false 返回完整 JSON，适合先验证媒体输出；true 返回 SSE，需拼接 delta.content。"
	chatProperties["image_size"] = map[string]any{"type": "string", "enum": []string{"512", "1K", "2K", "4K"}, "description": "图片输出边长。取值 512、1K、2K、4K。AI Studio 要求 K 大写；Flow 大小写均可。Flow 公开图片模型不再靠模型名后缀选择分辨率；显式 1K/512 表示不放大。图片请求请同时给足够大的 max_tokens，2048 已配合 4K 返回过图；省略时正文可能为空。"}
	chatProperties["aspect_ratio"] = map[string]any{"type": "string", "example": "16:9", "description": "Flow 图片画幅，常见 16:9 / landscape、9:16 / portrait、1:1 / square、4:3、3:4。未传时沿用基础模型或旧别名的默认画幅。"}
	chatProperties["resolution"] = map[string]any{"type": "string", "enum": []string{"360p", "720p", "1080p", "4k"}, "description": "Omni 聊天视频分辨率。4k 的 k 小写。不是 /v1/videos 长任务的 size。"}
	chatProperties["max_tokens"].(map[string]any)["description"] = "输出 token 上限。图片生成不要省略；本机省略时曾 HTTP 200 且没有图片，2048 配 image_size 4K 返回过图。"
	schemas["ChatMessage"].(map[string]any)["properties"].(map[string]any)["content"] = map[string]any{
		"description": "推荐使用字符串。结构化内容中，当前 native 模式只提取 type=text 的文本段。",
		"oneOf":       []any{map[string]any{"type": "string"}, map[string]any{"type": "array", "items": map[string]any{"type": "object"}}},
	}
	addVideoAPIDocs(paths, schemas)
	addMediaPassthroughDocs(paths, schemas)
}

func nativeMediaRequest(modelID, prompt string) map[string]any {
	return map[string]any{"model": modelID, "messages": []any{map[string]any{"role": "user", "content": prompt}}, "stream": false}
}

func mediaExample(summary string, value any) map[string]any {
	return map[string]any{"summary": summary, "value": value}
}

func mediaChatResponse(modelID, content string) map[string]any {
	return map[string]any{
		"id": "chatcmpl-example", "object": "chat.completion", "created": 1760000000, "model": modelID,
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
		"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 20, "total_tokens": 30},
	}
}

func addVideoAPIDocs(paths, schemas map[string]any) {
	create := paths["/v1/videos"].(map[string]any)["post"].(map[string]any)
	create["description"] = `所有视频模型通用，不区分提供方。model 和 prompt 必填，创建成功返回 202 JSON 和任务 id，此时还没有视频文件。使用返回的真实 id 轮询 GET /v1/videos/{id}，status=completed 后请求 GET /v1/videos/{id}/content 下载 MP4；status=failed 则终止轮询，此时 error 始终存在，上游没有给出原因时 message 为「视频生成失败，上游未说明原因」。

生成方式、档位、画幅与时长都是请求参数，不编码进模型 ID：mode 选 text_to_video / image_to_video / first_last_frame；图生视频请显式传 image_to_video，省略 mode 不会因为带了图片就自动切换。mode=extend 或非空 video 当前返回 400 unsupported_parameter，Flow 的旧 -extend 别名同样拒绝。quality 选 lite / fast / quality，仅 Flow veo-3.1 使用。画幅用 aspect_ratio（Flow 常见 16:9 / landscape、9:16 / portrait、1:1 / square；MiniMax 另支持 4:3 / 3:4 / 21:9），时长用 seconds（也接受 "8s"），分辨率用 resolution（Flow / AI Studio：360p、720p、1080p、4k，4k 的 k 小写；MiniMax：768P / 1080P / 2K / 4K）。GET /v1/models 只返回模型和用途，不返回参数能力。progress 始终返回 0 到 100，创建时为 0。Flow / AI Studio 会预校验部分参数并可能返回 400，第三方 / MiniMax 由上游校验。参考素材用 images，每项 {url, role}；Flow 主要按数组顺序取图，AI Studio 只认 data URI 首帧，第三方 / MiniMax 按顺序发送。

` + "```bash\n" + `curl http://localhost:8800/v1/videos \
  -H 'Authorization: Bearer sk-xxxxxxxx' \
  -H 'Content-Type: application/json' \
  -d '{"model":"veo-3.1","prompt":"a red apple on a table, slow push-in, no text or watermark","quality":"fast","seconds":8,"aspect_ratio":"16:9","resolution":"1080p"}'
` + "```\n" + `
省略参数时沿用模型或上游默认值。具体时长、比例和分辨率组合由承接的引擎或上游校验；示例参数需该模型支持。HTTP 429 表示上游限流或配额问题，需检查对应账户资格、计费和用量，降低分辨率不能保证恢复。`
	create["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["examples"] = map[string]any{
		"text":      mediaExample("文生视频", map[string]any{"model": "veo-3.1", "prompt": "a red apple on a table, slow push-in, no text or watermark", "quality": "fast", "seconds": 8, "aspect_ratio": "16:9", "resolution": "1080p"}),
		"image":     mediaExample("图生视频", map[string]any{"model": "veo-3.1", "prompt": "镜头缓缓推近", "mode": "image_to_video", "images": []any{map[string]any{"url": "https://example.com/forest.png", "role": "first_frame"}}}),
		"firstLast": mediaExample("首尾帧", map[string]any{"model": "veo-3.1", "prompt": "镜头从森林推近湖面", "mode": "first_last_frame", "seconds": 6, "images": []any{map[string]any{"url": "https://example.com/forest.png", "role": "first_frame"}, map[string]any{"url": "https://example.com/lake.png", "role": "last_frame"}}}),
	}
	created := map[string]any{"id": "video_abc123", "object": "video", "status": "in_progress", "model": "veo-3.1", "created_at": 1760000000, "seconds": "8", "progress": 0}
	create["responses"].(map[string]any)["202"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["example"] = created
	create["responses"].(map[string]any)["429"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["example"] = map[string]any{"error": map[string]any{"message": "上游返回 HTTP 429: You exceeded your current quota", "type": "rate_limit_error", "code": "rate_limit_exceeded"}}
	poll := paths["/v1/videos/{id}"].(map[string]any)["get"].(map[string]any)
	poll["description"] = "用创建响应中的 id 查询（示例 video_abc123 是占位符）。in_progress：等待数秒后继续查询；progress 始终存在，为 0 到 100，创建时为 0。completed：读取 output.url 或下载 /v1/videos/{id}/content；failed：生成结束但没有输出文件，停止轮询；error 始终存在，上游没有给出原因时 message 为「视频生成失败，上游未说明原因」。\n\n```bash\ncurl http://localhost:8800/v1/videos/video_abc123 -H 'Authorization: Bearer sk-xxxxxxxx'\n```"
	completed := map[string]any{"id": "video_abc123", "object": "video", "status": "completed", "model": "veo-3.1", "created_at": 1760000000, "seconds": "8", "progress": 100, "output": map[string]any{"file_id": "file_example", "mime_type": "video/mp4", "url": "/v1/videos/video_abc123/content"}}
	failed := map[string]any{"id": "video_abc123", "object": "video", "status": "failed", "model": "veo-3.1", "progress": 0, "error": map[string]any{"code": "content_policy", "message": "提示词违反内容策略"}}
	poll["responses"].(map[string]any)["200"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["examples"] = map[string]any{"inProgress": mediaExample("生成中", created), "completed": mediaExample("可下载", completed), "failed": mediaExample("生成失败", failed)}
	download := paths["/v1/videos/{id}/content"].(map[string]any)["get"].(map[string]any)
	download["description"] = "仅 status=completed 且存在输出文件时返回视频二进制。将响应保存到文件；未完成或没有输出文件时返回 409 JSON。\n\n```bash\ncurl http://localhost:8800/v1/videos/video_abc123/content -H 'Authorization: Bearer sk-xxxxxxxx' -o output.mp4\n```"
	props := schemas["VideoCreateRequest"].(map[string]any)["properties"].(map[string]any)
	descriptions := map[string]string{
		"model":        "GET /v1/models 中支持视频长任务的模型 ID。需要账户具备生成资格和可用额度。",
		"prompt":       "视频内容描述，必填且不能全为空白。",
		"mode":         "生成方式：text_to_video、image_to_video、first_last_frame。图生视频请显式传 image_to_video；省略时由引擎按默认行为处理，不会仅因带图自动切换。",
		"quality":      "生成档位：lite、fast、quality，仅 Flow veo-3.1 使用；其他引擎忽略。",
		"seconds":      "时长（秒），整数或整数文本，如 8 或 \"8\"，也接受 \"8s\"。省略时沿用模型默认时长。",
		"aspect_ratio": "画幅。Flow 支持 16:9 / 9:16 / 1:1（含 landscape / portrait / square）；AI Studio 常见 16:9、9:16；MiniMax 另支持 4:3、3:4、21:9；第三方原样发送。省略时沿用模型默认画幅。",
		"resolution":   "首选分辨率。Flow / AI Studio：360p、720p、1080p、4k（k 小写）。Flow 文生视频在省略或指定 720p 时不向提交请求写入分辨率槽，沿用上游默认（约 720p）；1080p / 4k 仍会写入枚举，但当前没有单独的放大步骤，不保证真正输出该分辨率。MiniMax：768P、1080P、2K、4K，也接受宽x高并按高度换算档位；第三方原样发送。取值取决于模型和上游。",
		"n":            "结果数量，默认 1；多数上游只接受 1。",
		"images":       "参考素材，每项 {url, role}。role 取 first_frame、last_frame、reference，省略视为 reference。Flow 主要按数组顺序，AI Studio 只把 data URI 首帧用于图生，第三方 / MiniMax 按顺序发送。",
	}
	for name, description := range descriptions {
		props[name].(map[string]any)["description"] = description
	}
	props["prompt"].(map[string]any)["example"] = "被浓雾笼罩的森林，体现阴森的感觉"
	videoProps := schemas["VideoResponse"].(map[string]any)["properties"].(map[string]any)
	videoProps["id"].(map[string]any)["description"] = "任务 ID，查询和下载必须使用创建时返回的原值。"
	videoProps["seconds"].(map[string]any)["description"] = "时长以字符串返回，例如 \"8\"。"
	videoProps["status"].(map[string]any)["description"] = "in_progress 继续轮询；completed 下载视频；failed 停止轮询。"
	videoProps["progress"].(map[string]any)["description"] = "始终存在，范围 0 到 100；创建响应为 0。"
	videoProps["output"].(map[string]any)["description"] = "有输出文件时出现；url 为本服务的下载路径，下载仍需 API Key。"
	videoProps["error"].(map[string]any)["description"] = "status=failed 时始终存在；上游没有给出原因时 message 为「视频生成失败，上游未说明原因」。code 是机器可读的错误码，上游没给时缺省；message 是面向人的说明。"
}

func addMediaPassthroughDocs(paths, schemas map[string]any) {
	schemas["ImageGenerationRequest"] = map[string]any{"type": "object", "required": []string{"model", "prompt"}, "additionalProperties": true, "properties": map[string]any{
		"model":           map[string]any{"type": "string", "description": "图片模型 ID；以 GET /v1/models 的实际目录为准。"},
		"prompt":          map[string]any{"type": "string", "description": "图片内容描述。"},
		"n":               map[string]any{"type": "integer", "example": 1, "description": "生成数量；支持范围和默认值由上游定义。"},
		"size":            map[string]any{"type": "string", "example": "1024x1024", "description": "图片尺寸；可用值由上游定义。"},
		"response_format": map[string]any{"type": "string", "example": "b64_json", "description": "常见 url 或 b64_json；仅在上游支持时有效。"},
		"aspect_ratio":    map[string]any{"type": "string", "example": "16:9", "description": "网关扩展字段：直接给宽高比（1:1、3:4、4:3、9:16、16:9，或 landscape / portrait / square），优先于 size 的折算。Flow 公开图片模型用此字段选画幅，不必再换带后缀的型号。"},
		"image_size":      map[string]any{"type": "string", "example": "1K", "description": "网关扩展字段：输出分辨率，取值 512、1K、2K、4K（Flow 大小写均可）。Flow 公开图片模型不再靠模型名后缀选择分辨率；显式传 1K/512 表示不放大。未传时，旧的带 -2k/-4k 后缀的别名仍沿用其默认放大。"},
	}}
	schemas["ImageGenerationResponse"] = map[string]any{"type": "object", "additionalProperties": true, "properties": map[string]any{
		"created": map[string]any{"type": "integer"},
		"data":    map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": true, "properties": map[string]any{"url": map[string]any{"type": "string", "description": "上游返回的图片 URL。"}, "b64_json": map[string]any{"type": "string", "description": "Base64 图片数据，解码后保存；格式以实际上游响应为准。"}}}},
	}}
	schemas["AudioSpeechRequest"] = map[string]any{"type": "object", "required": []string{"model", "input", "voice"}, "additionalProperties": true, "properties": map[string]any{
		"model":           map[string]any{"type": "string", "description": "配置的上游所支持的语音模型 ID；替换示例占位值。"},
		"input":           map[string]any{"type": "string", "description": "需要朗读的文本。"},
		"voice":           map[string]any{"type": "string", "description": "上游支持的声音名称；不同上游值不同，替换示例占位值。"},
		"response_format": map[string]any{"type": "string", "example": "mp3", "description": "输出格式，如 mp3/wav/pcm；支持范围和默认值由上游定义。"},
		"speed":           map[string]any{"type": "number", "example": 1, "description": "语速；是否支持及范围由上游定义。"},
	}}
	image := mediaPassthroughOperation("图片", "图片生成（OpenAI 兼容）", "ImageGenerationRequest")
	image["description"] = `两条路都通：

1. 上游自己实现了 /v1/images/generations（engine_aistudio.mode=upstream、passthrough=true，或第三方 Key 上游）——请求原样转发，响应沿用上游结构。
2. 上游只有「生成」能力（Google Flow、AI Studio native）——网关转为内部生成调用，返回标准 {"created":…,"data":[{"b64_json":…}]} 结构；此时 size 会折算成宽高比，n 会按张数多次生成。

` + "```bash\n" + `curl http://localhost:8800/v1/images/generations \
  -H 'Authorization: Bearer sk-xxxxxxxx' \
  -H 'Content-Type: application/json' \
  -d '{"model":"gemini-3.1-flash-lite-image","prompt":"被浓雾笼罩的森林","n":1,"size":"1024x1024","response_format":"b64_json"}'
` + "```\n" + `
响应为 data[].url 或 data[].b64_json，后者需要 Base64 解码后保存图片。原生图片生成也可以用 /v1/chat/completions（媒体在 choices[0].message.content）。

画幅还可以用网关扩展字段 aspect_ratio 直接给（1:1、3:4、4:3、9:16、16:9，或 landscape / portrait / square）。Flow 公开目录只列出 gemini-3.1-flash-image 和 gemini-3.1-flash-lite-image，画幅与分辨率请用 aspect_ratio 和 image_size；旧的带后缀 ID（如 gemini-3.1-flash-image-landscape）仍可作为别名，未覆盖参数时沿用别名默认值。`
	image["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["example"] = map[string]any{"model": "gemini-3.1-flash-lite-image", "prompt": "被浓雾笼罩的森林", "n": 1, "size": "1024x1024", "response_format": "b64_json"}
	image["responses"].(map[string]any)["200"] = map[string]any{"description": "上游图片结果（下方为常见 OpenAI 兼容结构）", "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/ImageGenerationResponse"}, "examples": map[string]any{"base64": mediaExample("Base64 图片（内容已省略）", map[string]any{"created": 1760000000, "data": []any{map[string]any{"b64_json": "<图片Base64>"}}}), "url": mediaExample("图片 URL", map[string]any{"created": 1760000000, "data": []any{map[string]any{"url": "https://example.com/image.png"}}})}}}}
	paths["/v1/images/generations"] = map[string]any{"post": image}
	audio := mediaPassthroughOperation("音频", "语音生成（upstream 专用接口）", "AudioSpeechRequest")
	audio["description"] = `前提：engine_aistudio.enabled=true、mode=upstream、passthrough=true，且 base_url 对应的上游实现 /v1/audio/speech。native 模式调用此路径返回 502；原生音频生成请使用 /v1/chat/completions。

这是文本转语音示例。替换模型和声音占位值，确认上游支持输出格式后使用；音乐生成或实时语音需上游另有对应协议。网关原样转发请求体，参数范围和默认值由上游定义。

` + "```bash\n" + `curl http://localhost:8800/v1/audio/speech \
  -H 'Authorization: Bearer sk-xxxxxxxx' \
  -H 'Content-Type: application/json' \
  -d '{"model":"<上游语音模型ID>","input":"欢迎来到雾中的森林。","voice":"<上游声音名称>","response_format":"mp3"}' \
  -o speech.mp3
` + "```\n" + `
成功时通常返回音频二进制，直接保存即可；失败时可能返回 JSON 错误，保存后需检查 HTTP 状态和 Content-Type。与原生聊天接口中的 Markdown data URI 输出不同。`
	audio["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["example"] = map[string]any{"model": "<上游语音模型ID>", "input": "欢迎来到雾中的森林。", "voice": "<上游声音名称>", "response_format": "mp3"}
	audio["responses"].(map[string]any)["200"] = map[string]any{"description": "上游音频二进制，格式由上游和 response_format 决定", "content": map[string]any{"audio/mpeg": map[string]any{"schema": map[string]any{"type": "string", "format": "binary"}}, "audio/wav": map[string]any{"schema": map[string]any{"type": "string", "format": "binary"}}, "application/octet-stream": map[string]any{"schema": map[string]any{"type": "string", "format": "binary"}}}}
	paths["/v1/audio/speech"] = map[string]any{"post": audio}
	// OpenAPI 模板路径参数需显式声明；泛型路径仍供其他上游端点参考。
	for _, path := range []string{"/v1/images/{path}", "/v1/audio/{path}", "/v1/music/{path}", "/v1/files/{path}", "/v1/embeddings/{path}"} {
		item := paths[path].(map[string]any)
		item["parameters"] = []any{map[string]any{"name": "path", "in": "path", "required": true, "description": "上游端点后缀，字段、方法和响应以对应上游文档为准。", "schema": map[string]any{"type": "string"}}}
		item["post"].(map[string]any)["description"] = "仅 engine_aistudio.mode=upstream 且 passthrough=true 可用，需上游实现对应端点。图片生成见 /v1/images/generations（原生与透传都支持），语音生成见 /v1/audio/speech，音乐生成见 /v1/music/generations（统一规范，所有供应商通用）；native 模式媒体生成见 /v1/chat/completions。"
	}
}

func mediaPassthroughOperation(tag, summary, schema string) map[string]any {
	return map[string]any{
		"tags": []string{tag}, "summary": summary,
		"requestBody": map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/" + schema}}}},
		"responses": map[string]any{
			"401":     map[string]any{"description": "客户端 API Key 无效或上游认证失败"},
			"429":     map[string]any{"description": "网关限流或上游配额限制；上游错误正文原样返回"},
			"502":     map[string]any{"description": "未启用 upstream 透传；其他上游状态码和响应沿用上游协议"},
			"default": map[string]any{"description": "其他上游响应，状态码、Content-Type 和正文原样返回"},
		},
	}
}
