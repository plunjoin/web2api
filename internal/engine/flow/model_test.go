package flow

import "testing"

// TestBareImageModelAliases 确认 Flow 声明了不带画幅后缀的裸名图片模型。
//
// 裸名（gemini-3.1-flash-image / gemini-3.1-flash-lite-image）在第三方 Key
// 目录里也存在，但那条上游连不通。Flow 在引擎注册顺序上排在 custom 之前，
// 只要它声明这些裸名，路由就落到 Flow 而不是那条死上游。
func TestBareImageModelAliases(t *testing.T) {
	for _, id := range []string{"gemini-3.1-flash-image", "gemini-3.1-flash-lite-image"} {
		item, ok := findImageModel(id)
		if !ok {
			t.Errorf("Flow 未声明裸名模型 %q", id)
			continue
		}
		if item.ModelName != "BELUGA" && item.ModelName != "HARBOR_SEAL" {
			t.Errorf("%q 的上游模型名 = %q, 不该是未知的值", id, item.ModelName)
		}
		if item.AspectRatio != "IMAGE_ASPECT_RATIO_SQUARE" {
			t.Errorf("%q 的缺省画幅 = %q, want 方形", id, item.AspectRatio)
		}
		if item.Upsample != "" {
			t.Errorf("%q 不该带分辨率后缀, got %q", id, item.Upsample)
		}
	}
}

// TestBareImageModelAliasesInCatalog 确认裸名出现在模型目录里。
//
// 目录决定 /v1/models 的输出和路由时的可用性判定：不在目录里的模型，
// matchSubscriptionCatalog 不会把请求判给 Flow。
func TestBareImageModelAliasesInCatalog(t *testing.T) {
	catalog := flowModelCatalog("flow")
	seen := make(map[string]bool, len(catalog))
	for _, info := range catalog {
		if seen[info.ID] {
			t.Errorf("模型目录里有重复 ID: %q", info.ID)
		}
		seen[info.ID] = true
	}
	for _, id := range []string{"gemini-3.1-flash-image", "gemini-3.1-flash-lite-image"} {
		if !seen[id] {
			t.Errorf("模型目录里缺少裸名 %q", id)
		}
	}
}

// TestImageModelIDsUnique 确认图片模型 ID 没有重复。
//
// 重复 ID 会让 findImageModel 永远命中第一条，目录里也会出现同名两份，
// 下游按 ID 选中哪一个就成了随机的。
func TestImageModelIDsUnique(t *testing.T) {
	seen := make(map[string]bool, len(imageModels))
	for _, item := range imageModels {
		if seen[item.ID] {
			t.Errorf("图片模型 ID 重复: %q", item.ID)
		}
		seen[item.ID] = true
	}
}

// TestEveryImageModelAspectRatioResolves 确认目录里的每个图片模型都能解析出
// 宽高比枚举。
//
// 这是这次线上故障的直接原因：目录存的是上游枚举全名
// （IMAGE_ASPECT_RATIO_LANDSCAPE_FOUR_THREE），而映射函数只认剥掉前缀后的
// 简写，于是 generateImage 在发请求之前就报「不支持的图片宽高比」，
// 30 个图片模型被批量检查逐个判为不可用并自动停用。
//
// 逐个模型断言，任何一个新增的枚举名解析不了都会在这里暴露。
func TestEveryImageModelAspectRatioResolves(t *testing.T) {
	for _, item := range imageModels {
		if _, err := imageAspectRatio(item.AspectRatio); err != nil {
			t.Errorf("模型 %q 的画幅 %q 解析失败: %v", item.ID, item.AspectRatio, err)
		}
	}
}

// TestPublicImageCatalogCollapsed 确认公开目录只列出基础图片模型。
func TestPublicImageCatalogCollapsed(t *testing.T) {
	var imageIDs []string
	for _, info := range flowModelCatalog("flow") {
		if _, ok := findImageModel(info.ID); ok {
			imageIDs = append(imageIDs, info.ID)
		}
	}
	if len(imageIDs) != 2 {
		t.Fatalf("公开图片模型应只有 2 个基础模型, got %v", imageIDs)
	}
	seen := map[string]bool{}
	for _, id := range imageIDs {
		seen[id] = true
	}
	for _, id := range []string{"gemini-3.1-flash-image", "gemini-3.1-flash-lite-image"} {
		if !seen[id] {
			t.Errorf("公开目录缺少基础模型 %q", id)
		}
	}
	for _, id := range []string{
		"gemini-3.1-flash-image-landscape",
		"gemini-3.1-flash-image-landscape-4k",
		"gemini-3.1-flash-image-four-three",
		"gemini-3.1-flash-lite-image-portrait-2k",
	} {
		if seen[id] {
			t.Errorf("别名 %q 不应出现在公开目录", id)
		}
	}
}

// TestSuffixedImageModelsRemainAliases 确认旧的画幅/分辨率 ID 仍能解析。
func TestSuffixedImageModelsRemainAliases(t *testing.T) {
	ids := []string{
		"gemini-3.1-flash-image-landscape",
		"gemini-3.1-flash-image-landscape-2k",
		"gemini-3.1-flash-image-landscape-4k",
		"gemini-3.1-flash-image-portrait",
		"gemini-3.1-flash-image-square",
		"gemini-3.1-flash-image-four-three",
		"gemini-3.1-flash-image-four-three-2k",
		"gemini-3.1-flash-image-four-three-4k",
		"gemini-3.1-flash-image-three-four",
		"gemini-3.1-flash-lite-image-landscape",
	}
	for _, id := range ids {
		if _, ok := findImageModel(id); !ok {
			t.Errorf("别名 %q 应仍能解析", id)
		}
		if !flowRecognizesModel(id) {
			t.Errorf("flowRecognizesModel(%q) = false", id)
		}
	}
}
