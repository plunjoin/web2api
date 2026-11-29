package gateway

import (
	"encoding/json"
	"testing"
)

// TestIsImageGenerationEndpoint 确认只有 POST /v1/images/generations 走新处理器。
//
// 其它 /v1/images/* 路径（edits、variations、models）仍走通用透传，不能被
// 图片生成处理器截走。
func TestIsImageGenerationEndpoint(t *testing.T) {
	cases := []struct {
		method string
		path   string
		want   bool
	}{
		{"POST", "/v1/images/generations", true},
		{"POST", "/v1/images/generations/", true},
		{"GET", "/v1/images/generations", false},
		{"POST", "/v1/images/edits", false},
		{"POST", "/v1/images/variations", false},
		{"GET", "/v1/images/models", false},
		{"POST", "/v1/music/generations", false},
	}
	for _, c := range cases {
		if got := isImageGenerationEndpoint(c.method, c.path); got != c.want {
			t.Errorf("isImageGenerationEndpoint(%q, %q) = %v, want %v", c.method, c.path, got, c.want)
		}
	}
}

// TestExtractImageItemsFromDataURI 确认引擎返回的 data URI 能拆成标准结果项。
//
// Flow 的 Chat 返回的是 "data:image/png;base64,xxx"，b64_json 要的是裸
// Base64（不带 data: 前缀），url 可以保留完整 data URI。
func TestExtractImageItemsFromDataURI(t *testing.T) {
	items := extractImageItems("data:image/png;base64,QUJD")
	if len(items) != 1 {
		t.Fatalf("应当解析出 1 张图片, got %d", len(items))
	}
	if items[0].B64JSON != "QUJD" {
		t.Errorf("b64_json = %q, want %q", items[0].B64JSON, "QUJD")
	}
	if items[0].URL != "data:image/png;base64,QUJD" {
		t.Errorf("url = %q, want 完整 data URI", items[0].URL)
	}
}

// TestExtractImageItemsFromMarkdown 确认 Markdown 图片链接也能解析。
func TestExtractImageItemsFromMarkdown(t *testing.T) {
	items := extractImageItems("生成完成 ![media](data:image/jpeg;base64,QUJD)")
	if len(items) != 1 {
		t.Fatalf("应当解析出 1 张图片, got %d", len(items))
	}
	if items[0].B64JSON != "QUJD" {
		t.Errorf("b64_json = %q, want %q", items[0].B64JSON, "QUJD")
	}
}

// TestExtractImageItemsFromURL 确认裸 URL 也能解析（上游可能直接给图片地址）。
func TestExtractImageItemsFromURL(t *testing.T) {
	items := extractImageItems("https://example.com/a.png")
	if len(items) != 1 {
		t.Fatalf("应当解析出 1 张图片, got %d", len(items))
	}
	if items[0].URL != "https://example.com/a.png" {
		t.Errorf("url = %q", items[0].URL)
	}
	if items[0].B64JSON != "" {
		t.Errorf("裸 URL 不该有 b64_json, got %q", items[0].B64JSON)
	}
}

// TestExtractImageItemsIgnoresText 确认普通文本不会被误当成图片。
func TestExtractImageItemsIgnoresText(t *testing.T) {
	if items := extractImageItems("这是一段普通回答，没有图片。"); len(items) != 0 {
		t.Fatalf("普通文本不应解析出图片, got %d", len(items))
	}
}

// TestImageAspectFromSize 确认 OpenAI 的像素尺寸能折算成宽高比。
//
// 网关把 /v1/images/generations 的 size 翻成引擎认识的 aspect_ratio；
// 认不出的尺寸返回空串（用模型自带画幅），不报错。
func TestImageAspectFromSize(t *testing.T) {
	cases := map[string]string{
		"1024x1024": "1:1",
		"1536x1024": "4:3",
		"1792x1024": "16:9",
		"1024x1536": "3:4",
		"1024x1792": "9:16",
		"512x512":   "",
	}
	for size, want := range cases {
		if got := imageAspectFromSize(size); got != want {
			t.Errorf("imageAspectFromSize(%q) = %q, want %q", size, got, want)
		}
	}
}

// TestImageAspectFromRequest 确认显式的 aspect_ratio 优先于 size。
func TestImageAspectFromRequest(t *testing.T) {
	req := imageGenerationRequest{AspectRatio: "3:4", Size: "1024x1024"}
	if got := imageAspectFromRequest(req); got != "3:4" {
		t.Errorf("显式 aspect_ratio 应优先, got %q", got)
	}
	req = imageGenerationRequest{Size: "1024x1536"}
	if got := imageAspectFromRequest(req); got != "3:4" {
		t.Errorf("没有显式 aspect_ratio 时按 size 折算, got %q", got)
	}
}

// TestBuildImageChatRequestCarriesAspect 确认画幅被塞进 Extra。
//
// 网关的聊天解码器不会填 Extra（那是 json:"-" 字段），只有在这里直接填，
// 引擎的 applyImageRequest 才能读到 aspect_ratio。
func TestBuildImageChatRequestCarriesAspect(t *testing.T) {
	chatReq := buildImageChatRequest("gemini-3.1-flash-image", "画一只猫", imageGenerationRequest{
		AspectRatio: "16:9",
	})
	if len(chatReq.Extra) == 0 {
		t.Fatal("Extra 不应为空")
	}
	var extra struct {
		AspectRatio string `json:"aspect_ratio"`
	}
	if err := json.Unmarshal(chatReq.Extra, &extra); err != nil {
		t.Fatal(err)
	}
	if extra.AspectRatio != "16:9" {
		t.Errorf("aspect_ratio = %q, want %q", extra.AspectRatio, "16:9")
	}
	if chatReq.Model != "gemini-3.1-flash-image" {
		t.Errorf("model = %q", chatReq.Model)
	}
	if len(chatReq.Messages) != 1 || chatReq.Messages[0].Text() != "画一只猫" {
		t.Errorf("提示词没有带到 Chat 请求: %+v", chatReq.Messages)
	}
}

// TestBuildImageChatRequestCarriesSizeAndAspect 确认分辨率与画幅同时传给引擎。
//
// 两者是独立参数，引擎分别应用，不再互相覆盖。
func TestBuildImageChatRequestCarriesSizeAndAspect(t *testing.T) {
	chatReq := buildImageChatRequest("gemini-3.1-flash-image", "画一只猫", imageGenerationRequest{
		AspectRatio: "16:9",
		ImageSize:   "2k",
	})
	var extra struct {
		ImageSize   string `json:"image_size"`
		AspectRatio string `json:"aspect_ratio"`
	}
	if err := json.Unmarshal(chatReq.Extra, &extra); err != nil {
		t.Fatal(err)
	}
	if extra.ImageSize != "2k" {
		t.Errorf("image_size = %q, want %q", extra.ImageSize, "2k")
	}
	if extra.AspectRatio != "16:9" {
		t.Errorf("aspect_ratio = %q, want %q", extra.AspectRatio, "16:9")
	}
	if chatReq.ImageSize != "2k" {
		t.Errorf("ChatRequest.ImageSize = %q, want 2k", chatReq.ImageSize)
	}
}

// TestTruncateForLog 确认长文本在日志里被截断。
func TestTruncateForLog(t *testing.T) {
	long := ""
	for range 500 {
		long += "x"
	}
	got := truncateForLog(long)
	if len(got) > 210 {
		t.Errorf("长文本应当被截断, 长度 %d", len(got))
	}
	if truncateForLog("短") != "短" {
		t.Error("短文本不该被截断")
	}
}
