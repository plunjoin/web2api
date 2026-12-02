package gateway

import (
	"encoding/json"
	"testing"
)

// TestPublicAPISpecHasMusicEntry 确认 OpenAPI 文档里有音乐生成统一接口。
//
// 统一规范的「对外可见部分」不只是响应结构，还包括文档：
// 调用方要能从 /v1/docs 知道音乐接口的字段与返回形状。
func TestPublicAPISpecHasMusicEntry(t *testing.T) {
	spec := publicAPISpec()

	paths, ok := spec["paths"].(map[string]any)
	if !ok {
		t.Fatal("paths 不是 map")
	}
	for _, path := range []string{"/v1/music/generations", "/v1/audio/generations"} {
		item, ok := paths[path].(map[string]any)
		if !ok {
			t.Fatalf("缺少路径 %s", path)
		}
		post, ok := item["post"].(map[string]any)
		if !ok {
			t.Fatalf("%s 没有 POST 操作", path)
		}
		if summary, _ := post["summary"].(string); summary == "" {
			t.Fatalf("%s 缺少 summary", path)
		}
		if desc, _ := post["description"].(string); desc == "" {
			t.Fatalf("%s 缺少 description", path)
		}
	}

	schemas := spec["components"].(map[string]any)["schemas"].(map[string]any)
	for _, name := range []string{"MusicGenerationRequest", "MusicGenerationResponse", "MusicClip", "MusicMeta"} {
		if _, ok := schemas[name]; !ok {
			t.Fatalf("缺少 schema %s", name)
		}
	}

	// 统一规范的请求字段必须都写进文档，否则调用方只能靠试。
	req := schemas["MusicGenerationRequest"].(map[string]any)["properties"].(map[string]any)
	for _, field := range []string{"model", "prompt", "instrumental", "lyrics", "duration", "bpm", "seed", "title", "ghostwriter", "response_format"} {
		if _, ok := req[field]; !ok {
			t.Fatalf("请求 schema 缺少字段 %s", field)
		}
	}

	resp := schemas["MusicGenerationResponse"].(map[string]any)["properties"].(map[string]any)
	for _, field := range []string{"created", "model", "data", "usage", "warnings", "music"} {
		if _, ok := resp[field]; !ok {
			t.Fatalf("响应 schema 缺少字段 %s", field)
		}
	}

	// 文档本身必须是合法 JSON（可以直接喂给 Swagger UI / Postman）。
	if _, err := json.Marshal(spec); err != nil {
		t.Fatalf("OpenAPI 文档序列化失败: %v", err)
	}
}
