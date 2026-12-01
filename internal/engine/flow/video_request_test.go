package flow

import (
	"errors"
	"strings"
	"testing"

	"web2api/internal/engine"
	"web2api/internal/model"
)

func applyVideo(t *testing.T, id string, seconds int, aspect string) (videoModel, int) {
	t.Helper()
	item, ok := findVideoModel(id)
	if !ok {
		t.Fatalf("findVideoModel(%q) 失败", id)
	}
	got, err := applyVideoRequest(&item, engine.VideoRequest{DurationSeconds: seconds, AspectRatio: aspect})
	if err != nil {
		t.Fatalf("applyVideoRequest(%q, seconds=%d, aspect=%q): %v", id, seconds, aspect, err)
	}
	return item, got
}

func TestPublicVideoCatalogCollapsed(t *testing.T) {
	var videoIDs []string
	for _, info := range flowModelCatalog("flow") {
		if info.Kind != model.KindVideo {
			continue
		}
		videoIDs = append(videoIDs, info.ID)
	}
	if len(videoIDs) != len(listedVideoModelIDs) {
		t.Fatalf("公开视频模型应只有 %d 个基础模型, got %v", len(listedVideoModelIDs), videoIDs)
	}
	for i, id := range listedVideoModelIDs {
		if videoIDs[i] != id {
			t.Errorf("公开目录第 %d 个 = %q, want %q", i, videoIDs[i], id)
		}
	}
	for _, id := range videoIDs {
		if strings.Contains(id, "-landscape") || strings.Contains(id, "-portrait") {
			t.Errorf("公开目录不应出现画幅后缀: %q", id)
		}
		if _, ok := videoDurationFromID(id); ok {
			t.Errorf("公开目录不应出现时长后缀: %q", id)
		}
	}
}

func TestPublicImageCatalogUnchangedByVideoCollapse(t *testing.T) {
	var imageIDs []string
	for _, info := range flowModelCatalog("flow") {
		if info.Kind == model.KindImage {
			imageIDs = append(imageIDs, info.ID)
		}
	}
	if len(imageIDs) != 2 {
		t.Fatalf("公开图片模型应仍只有 2 个, got %v", imageIDs)
	}
}

func TestSuffixedVideoModelsRemainAliases(t *testing.T) {
	var aliases []string
	for _, item := range videoModels {
		if listedVideoModel(item) {
			continue
		}
		aliases = append(aliases, item.ID)
	}
	if len(aliases) < 74 {
		t.Fatalf("旧视频别名数量过少: %d", len(aliases))
	}
	for _, id := range aliases {
		if _, ok := findVideoModel(id); !ok {
			t.Errorf("别名 %q 应仍能解析", id)
		}
		if !flowRecognizesModel(id) {
			t.Errorf("flowRecognizesModel(%q) = false", id)
		}
	}
	// 原先目录里的全部旧 ID（含已有的裸名基础模型）都必须能解析。
	legacy := []string{
		"veo-3.1-lite-4s-landscape",
		"veo-3.1-lite-8s-portrait",
		"veo-3.1-fast-8s-portrait",
		"veo-3.1-quality-8s-portrait",
		"omni-1.1-flash-10s-landscape",
		"omni-1.2-flash-3s-portrait",
		"omni-1.2-flash-15s-landscape",
		"veo-3.1-lite-i2v-4s-portrait",
		"veo-3.1-fast-r2v-8s-portrait",
		"veo-3.1-quality-extend-8s-landscape",
		"veo-3.1-lite",
		"veo-3.1-fast",
		"veo-3.1-quality",
		"omni-1.1-flash",
		"omni-1.2-flash",
	}
	for _, id := range legacy {
		if _, ok := findVideoModel(id); !ok {
			t.Errorf("旧 ID %q 应仍能解析", id)
		}
	}
}

func TestNewVideoBaseModelsResolve(t *testing.T) {
	for _, id := range listedVideoModelIDs {
		if _, ok := findVideoModel(id); !ok {
			t.Errorf("基础模型 %q 未声明", id)
		}
		if !flowRecognizesModel(id) {
			t.Errorf("flowRecognizesModel(%q) = false", id)
		}
	}
}

func TestVideoModelIDsUnique(t *testing.T) {
	seen := make(map[string]bool, len(videoModels))
	for _, item := range videoModels {
		if seen[item.ID] {
			t.Errorf("视频模型 ID 重复: %q", item.ID)
		}
		seen[item.ID] = true
	}
}

func TestApplyVideoRequestAliasKeepsDefaults(t *testing.T) {
	item, seconds := applyVideo(t, "veo-3.1-lite-8s-landscape", 0, "")
	if item.ModelKey != "veo_3_1_t2v_lite" {
		t.Fatalf("未给参数时应沿用别名 ModelKey, got %q", item.ModelKey)
	}
	if item.AspectRatio != "VIDEO_ASPECT_RATIO_LANDSCAPE" {
		t.Fatalf("未给参数时应沿用别名画幅, got %q", item.AspectRatio)
	}
	if seconds != 8 {
		t.Fatalf("8s 别名的默认时长 = %d, want 8", seconds)
	}
}

func TestApplyVideoRequestSecondsAndAspectSelectModelKey(t *testing.T) {
	cases := []struct {
		id, aspect string
		seconds    int
		key        string
		wantAspect string
		wantSec    int
		refKey     string
		refDur     int
	}{
		{id: "veo-3.1-fast", seconds: 8, aspect: "9:16", key: "veo_3_1_t2v_fast_portrait", wantAspect: "VIDEO_ASPECT_RATIO_PORTRAIT", wantSec: 8},
		{id: "veo-3.1-fast", seconds: 4, aspect: "portrait", key: "veo_3_1_t2v_fast_4s_relaxed", wantAspect: "VIDEO_ASPECT_RATIO_PORTRAIT", wantSec: 4},
		{id: "veo-3.1-lite", seconds: 8, aspect: "9:16", key: "veo_3_1_t2v_lite", wantAspect: "VIDEO_ASPECT_RATIO_PORTRAIT", wantSec: 8},
		{id: "veo-3.1-quality", seconds: 8, aspect: "9:16", key: "veo_3_1_t2v_portrait", wantAspect: "VIDEO_ASPECT_RATIO_PORTRAIT", wantSec: 8},
		{id: "veo-3.1-lite-8s-landscape", seconds: 4, aspect: "", key: "veo_3_1_t2v_lite_4s", wantAspect: "VIDEO_ASPECT_RATIO_LANDSCAPE", wantSec: 4},
		{id: "veo-3.1-fast-8s-landscape", seconds: 0, aspect: "9:16", key: "veo_3_1_t2v_fast_portrait", wantAspect: "VIDEO_ASPECT_RATIO_PORTRAIT", wantSec: 8},
		{id: "omni-1.2-flash", seconds: 3, aspect: "portrait", key: "macaron_cookie_t2v_3s", wantAspect: "VIDEO_ASPECT_RATIO_PORTRAIT", wantSec: 3, refKey: "macaron_cookie_r2v_3s", refDur: 3},
		{id: "omni-1.1-flash", seconds: 0, aspect: "", key: "abra_t2v_8s", wantAspect: "VIDEO_ASPECT_RATIO_LANDSCAPE", wantSec: 15, refKey: "abra_r2v_8s", refDur: 15},
		{id: "omni-1.1-flash", seconds: 15, aspect: "16:9", key: "abra_t2v_8s", wantAspect: "VIDEO_ASPECT_RATIO_LANDSCAPE", wantSec: 15, refKey: "abra_r2v_8s", refDur: 15},
		{id: "omni-1.1-flash", seconds: 8, aspect: "", key: "abra_t2v_8s", wantAspect: "VIDEO_ASPECT_RATIO_LANDSCAPE", wantSec: 8, refKey: "abra_r2v_8s", refDur: 8},
		{id: "veo-3.1-lite-i2v", seconds: 4, aspect: "", key: "veo_3_1_i2v_s_lite_4s_fl", wantAspect: "VIDEO_ASPECT_RATIO_LANDSCAPE", wantSec: 4},
		{id: "veo-3.1-lite-i2v", seconds: 0, aspect: "", key: "veo_3_1_i2v_s_lite_6s_fl", wantAspect: "VIDEO_ASPECT_RATIO_LANDSCAPE", wantSec: 6},
		{id: "veo-3.1-fast-r2v", seconds: 0, aspect: "9:16", key: "veo_3_1_r2v_fast_portrait", wantAspect: "VIDEO_ASPECT_RATIO_PORTRAIT", wantSec: 8},
		// 家族模型不带参数时落到默认档位 lite；omni 家族沿用裸名的 15 秒默认。
		{id: "veo-3.1", seconds: 8, aspect: "16:9", key: "veo_3_1_t2v_lite", wantAspect: "VIDEO_ASPECT_RATIO_LANDSCAPE", wantSec: 8},
		{id: "omni-1.1", seconds: 0, aspect: "", key: "abra_t2v_8s", wantAspect: "VIDEO_ASPECT_RATIO_LANDSCAPE", wantSec: 15, refKey: "abra_r2v_8s", refDur: 15},
	}
	for _, tc := range cases {
		item, seconds := applyVideo(t, tc.id, tc.seconds, tc.aspect)
		if item.ModelKey != tc.key {
			t.Errorf("%s seconds=%d aspect=%q ModelKey=%q, want %q", tc.id, tc.seconds, tc.aspect, item.ModelKey, tc.key)
		}
		if item.AspectRatio != tc.wantAspect {
			t.Errorf("%s seconds=%d aspect=%q AspectRatio=%q, want %q", tc.id, tc.seconds, tc.aspect, item.AspectRatio, tc.wantAspect)
		}
		if seconds != tc.wantSec {
			t.Errorf("%s seconds=%d aspect=%q resolved=%d, want %d", tc.id, tc.seconds, tc.aspect, seconds, tc.wantSec)
		}
		if tc.refKey != "" && item.ReferenceKey != tc.refKey {
			t.Errorf("%s ReferenceKey=%q, want %q", tc.id, item.ReferenceKey, tc.refKey)
		}
		if tc.refDur != 0 && item.ReferenceDuration != tc.refDur {
			t.Errorf("%s ReferenceDuration=%d, want %d", tc.id, item.ReferenceDuration, tc.refDur)
		}
	}
}

func TestApplyVideoRequestLiteKeyDiffersFromQuality(t *testing.T) {
	lite, _ := applyVideo(t, "veo-3.1-lite", 8, "16:9")
	quality, _ := applyVideo(t, "veo-3.1-quality", 8, "16:9")
	if lite.ModelKey != "veo_3_1_t2v_lite" {
		t.Fatalf("lite 8s landscape ModelKey = %q, want veo_3_1_t2v_lite", lite.ModelKey)
	}
	if quality.ModelKey != "veo_3_1_t2v" {
		t.Fatalf("quality 8s landscape ModelKey = %q, want veo_3_1_t2v", quality.ModelKey)
	}
	if lite.ModelKey == quality.ModelKey {
		t.Fatalf("lite 与 quality 不应共用同一个上游键, got %q", lite.ModelKey)
	}
}

func applyVideoWith(t *testing.T, id string, request engine.VideoRequest) (videoModel, int) {
	t.Helper()
	item, ok := findVideoModel(id)
	if !ok {
		t.Fatalf("findVideoModel(%q) 失败", id)
	}
	got, err := applyVideoRequest(&item, request)
	if err != nil {
		t.Fatalf("applyVideoRequest(%q): %v", id, err)
	}
	return item, got
}

func TestApplyVideoRequestFamilyParamsSelectVariant(t *testing.T) {
	// quality=fast 的 8 秒竖屏键与横屏不同，参数必须选到 portrait 那条。
	fast, _ := applyVideoWith(t, "veo-3.1", engine.VideoRequest{Quality: "fast", DurationSeconds: 8, AspectRatio: "9:16"})
	if fast.ModelKey != "veo_3_1_t2v_fast_portrait" {
		t.Fatalf("veo-3.1 quality=fast 8s portrait ModelKey = %q, want veo_3_1_t2v_fast_portrait", fast.ModelKey)
	}
	if fast.VideoType != "t2v" {
		t.Fatalf("quality 只改档位，生成方式应为 t2v, got %q", fast.VideoType)
	}

	// 图生与首尾帧走同一条 i2v 路径，提交时再按参考图张数区分。
	for _, mode := range []string{engine.VideoModeImageToVideo, engine.VideoModeFirstLastFrame} {
		i2v, seconds := applyVideoWith(t, "veo-3.1", engine.VideoRequest{Mode: mode, DurationSeconds: 6})
		if i2v.VideoType != "i2v" {
			t.Errorf("mode=%s 应解析到 i2v, got %q", mode, i2v.VideoType)
		}
		if i2v.ModelKey != "veo_3_1_i2v_s_lite_6s_fl" {
			t.Errorf("mode=%s 6s landscape ModelKey = %q, want veo_3_1_i2v_s_lite_6s_fl", mode, i2v.ModelKey)
		}
		if seconds != 6 {
			t.Errorf("mode=%s 解析时长 = %d, want 6", mode, seconds)
		}
	}

}

func TestApplyVideoRequestFamilyRejectsBadParams(t *testing.T) {
	item, ok := findVideoModel("veo-3.1")
	if !ok {
		t.Fatal("missing veo-3.1")
	}
	if _, err := applyVideoRequest(&item, engine.VideoRequest{Quality: "ultra"}); err == nil || !errors.Is(err, engine.ErrInvalidRequest) {
		t.Fatalf("未知档位应报 ErrInvalidRequest, got %v", err)
	}
	if _, err := applyVideoRequest(&item, engine.VideoRequest{Mode: "storyboard"}); err == nil || !errors.Is(err, engine.ErrInvalidRequest) {
		t.Fatalf("未知生成方式应报 ErrInvalidRequest, got %v", err)
	}
	omni, ok := findVideoModel("omni-1.2")
	if !ok {
		t.Fatal("missing omni-1.2")
	}
	if _, err := applyVideoRequest(&omni, engine.VideoRequest{Quality: "fast"}); err == nil || !errors.Is(err, engine.ErrInvalidRequest) {
		t.Fatalf("omni 不接受档位，应报 ErrInvalidRequest, got %v", err)
	}
	for _, request := range []engine.VideoRequest{
		{Mode: engine.VideoModeExtend},
		{Video: "https://example.com/source.mp4"},
	} {
		if _, err := applyVideoRequest(&item, request); err == nil || !errors.Is(err, engine.ErrInvalidRequest) {
			t.Fatalf("续写请求应报 ErrInvalidRequest, got %v", err)
		}
	}
	extendAlias, ok := findVideoModel("veo-3.1-fast-extend")
	if !ok {
		t.Fatal("missing veo-3.1-fast-extend")
	}
	if _, err := applyVideoRequest(&extendAlias, engine.VideoRequest{}); err == nil || !errors.Is(err, engine.ErrInvalidRequest) {
		t.Fatalf("旧 extend 别名应报 ErrInvalidRequest, got %v", err)
	}
}

func TestApplyVideoRequestUnsupportedDuration(t *testing.T) {
	item, ok := findVideoModel("veo-3.1-lite")
	if !ok {
		t.Fatal("missing veo-3.1-lite")
	}
	_, err := applyVideoRequest(&item, engine.VideoRequest{DurationSeconds: 10})
	if err == nil {
		t.Fatal("10 秒应收错")
	}
	if !strings.Contains(err.Error(), "不支持时长 10 秒") {
		t.Fatalf("错误信息应指出不支持的时长, got %v", err)
	}
}

func TestApplyVideoRequestInvalidAspect(t *testing.T) {
	item, ok := findVideoModel("veo-3.1-lite")
	if !ok {
		t.Fatal("missing veo-3.1-lite")
	}
	_, err := applyVideoRequest(&item, engine.VideoRequest{AspectRatio: "21:9"})
	if err == nil {
		t.Fatal("不支持的画幅应收错")
	}
}

func TestVideoCapabilitiesDerivedFromCatalog(t *testing.T) {
	var eng Engine
	veo := eng.VideoCapabilities("veo-3.1")
	if got, want := veo.Qualities, []string{"lite", "fast", "quality"}; !equalStrings(got, want) {
		t.Errorf("veo-3.1 档位 = %v, want %v", got, want)
	}
	if got, want := veo.Modes, []string{engine.VideoModeTextToVideo, engine.VideoModeImageToVideo, engine.VideoModeFirstLastFrame}; !equalStrings(got, want) {
		t.Errorf("veo-3.1 生成方式 = %v, want %v", got, want)
	}
	if got, want := veo.Seconds, []int{4, 6, 8}; !equalInts(got, want) {
		t.Errorf("veo-3.1 时长 = %v, want %v", got, want)
	}
	if veo.MaxImages != 2 {
		t.Errorf("veo-3.1 参考图上限 = %d, want 2", veo.MaxImages)
	}

	omni := eng.VideoCapabilities("omni-1.2")
	if len(omni.Qualities) != 0 {
		t.Errorf("omni 没有档位, got %v", omni.Qualities)
	}
	if omni.Seconds[0] != 3 || omni.Seconds[len(omni.Seconds)-1] != 15 {
		t.Errorf("omni-1.2 时长应覆盖 3 到 15 秒, got %v", omni.Seconds)
	}
	if eng.VideoCapabilities("not-a-model").MaxImages != 0 || len(eng.VideoCapabilities("not-a-model").Modes) != 0 {
		t.Error("未知模型应返回零值能力")
	}
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func equalInts(got, want []int) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestEveryListedVideoBaseExists(t *testing.T) {
	for _, id := range listedVideoModelIDs {
		item, ok := findVideoModel(id)
		if !ok {
			t.Errorf("listedVideoModelIDs 含未声明的 %q", id)
			continue
		}
		if !listedVideoModel(item) {
			t.Errorf("listedVideoModel(%q) = false", id)
		}
	}
}
