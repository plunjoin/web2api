package flow

import (
	"strings"
	"testing"
)

// TestImageAspectRatioFromCatalog 确认目录里的图片模型（存的是上游枚举名）
// 都能映射成上游枚举值。
//
// 目录用 IMAGE_ASPECT_RATIO_LANDSCAPE 这类全名，用户请求里给的是 16:9 /
// landscape 这类简写，两边要落到同一个枚举值——否则 generateImage 会在
// 发请求之前就报错，30 个图片模型全部不可用。
func TestImageAspectRatioFromCatalog(t *testing.T) {
	cases := map[string]int{
		"IMAGE_ASPECT_RATIO_SQUARE":               aspectImageSquare,
		"IMAGE_ASPECT_RATIO_PORTRAIT":             aspectImagePortrait,
		"IMAGE_ASPECT_RATIO_LANDSCAPE":            aspectImageLandscape,
		"IMAGE_ASPECT_RATIO_PORTRAIT_THREE_FOUR":  aspectImageThreeFour,
		"IMAGE_ASPECT_RATIO_LANDSCAPE_FOUR_THREE": aspectImageFourThree,
	}
	for aspect, want := range cases {
		got, err := imageAspectRatio(aspect)
		if err != nil {
			t.Errorf("imageAspectRatio(%q) 报错: %v", aspect, err)
			continue
		}
		if got != want {
			t.Errorf("imageAspectRatio(%q) = %d, want %d", aspect, got, want)
		}
	}
}

// TestImageAspectRatioShortForms 确认用户侧的简写也照样能映射。
func TestImageAspectRatioShortForms(t *testing.T) {
	cases := map[string]int{
		"1:1":                          aspectImageSquare,
		"square":                       aspectImageSquare,
		"9:16":                         aspectImagePortrait,
		"portrait":                     aspectImagePortrait,
		"16:9":                         aspectImageLandscape,
		"landscape":                    aspectImageLandscape,
		"3:4":                          aspectImageThreeFour,
		"4:3":                          aspectImageFourThree,
		"16：9":                         aspectImageLandscape,
		"IMAGE_ASPECT_RATIO_LANDSCAPE": aspectImageLandscape,
	}
	for aspect, want := range cases {
		got, err := imageAspectRatio(aspect)
		if err != nil {
			t.Errorf("imageAspectRatio(%q) 报错: %v", aspect, err)
			continue
		}
		if got != want {
			t.Errorf("imageAspectRatio(%q) = %d, want %d", aspect, got, want)
		}
	}
}

// TestImageAspectRatioRejectsUnknown 确认认不出的画幅仍然报错。
func TestImageAspectRatioRejectsUnknown(t *testing.T) {
	if _, err := imageAspectRatio("21:9"); err == nil {
		t.Fatal("imageAspectRatio(\"21:9\") 应当报错")
	}
}

func TestVideoResolutionDefaultAnd720pLeftNull(t *testing.T) {
	if got := videoResolution(""); got != nil {
		t.Fatalf("空分辨率应返回 nil, got %v", *got)
	}
	if got := videoResolution("720p"); got != nil {
		t.Fatalf("720p 应返回 nil, got %v", *got)
	}
	if got := videoResolution("720P"); got != nil {
		t.Fatalf("720P 应返回 nil, got %v", *got)
	}
	if got := videoResolution(" 720p "); got != nil {
		t.Fatalf("带空白的 720p 应返回 nil, got %v", *got)
	}
	if got := videoResolution("360p"); got == nil || *got != resolution360p {
		t.Fatalf("360p = %v, want %d", got, resolution360p)
	}
	if got := videoResolution("1080p"); got == nil || *got != resolution1080p {
		t.Fatalf("1080p = %v, want %d", got, resolution1080p)
	}
	if got := videoResolution("4k"); got == nil || *got != resolution4K {
		t.Fatalf("4k = %v, want %d", got, resolution4K)
	}
	if got := videoResolution("unknown"); got != nil {
		t.Fatalf("未知分辨率应返回 nil, got %v", *got)
	}
}

func TestVideoTextRequestMetadataIsUpperUUIDAnd720pNull(t *testing.T) {
	const numericSID = "-7123456789012345678"
	request := videoTextRequest("a red apple on a table", "veo_3_1_t2v_lite_4s", aspectVideoLandscape, videoResolution("720p"))
	if len(request) != 8 {
		t.Fatalf("YhhmEf request 长度 = %d, want 8", len(request))
	}
	if request[1] != "veo_3_1_t2v_lite_4s" {
		t.Fatalf("model key = %v, want veo_3_1_t2v_lite_4s", request[1])
	}
	if request[7] != nil {
		t.Fatalf("720p 时 request[7] 应为 nil, got %#v", request[7])
	}
	meta, ok := request[4].([]any)
	if !ok || len(meta) < 6 {
		t.Fatalf("metadata 槽形态不对: %#v", request[4])
	}
	sessionID, _ := meta[4].(string)
	requestID, _ := meta[5].(string)
	if sessionID == numericSID {
		t.Fatal("metadata 槽位 4 不能使用数字 f.sid")
	}
	if metadataSessionKind(sessionID) != "uuid" {
		t.Fatalf("metadata 槽位 4 种类 = %q (%q), want uuid", metadataSessionKind(sessionID), sessionID)
	}
	if sessionID != strings.ToUpper(sessionID) || !uuidPattern.MatchString(sessionID) {
		t.Fatalf("metadata 槽位 4 应是大写 UUID, got %q", sessionID)
	}
	if metadataSessionKind(requestID) != "uuid" {
		t.Fatalf("metadata 槽位 5 种类 = %q (%q), want uuid", metadataSessionKind(requestID), requestID)
	}
	if sessionID == requestID {
		t.Fatal("metadata 会话 UUID 不应与请求 UUID 相同")
	}
}

func TestVideoTextRequestOmittedResolutionIsNull(t *testing.T) {
	request := videoTextRequest("prompt", "veo_3_1_t2v_lite", aspectVideoLandscape, videoResolution(""))
	if request[7] != nil {
		t.Fatalf("省略分辨率时 request[7] 应为 nil, got %#v", request[7])
	}
}

func TestVideoTextRequest1080pWritesEnum(t *testing.T) {
	request := videoTextRequest("prompt", "veo_3_1_t2v_lite_4s", aspectVideoLandscape, videoResolution("1080p"))
	got, ok := request[7].(*int)
	if !ok || got == nil || *got != resolution1080p {
		t.Fatalf("1080p 时 request[7] = %#v, want *%d", request[7], resolution1080p)
	}
}

func TestMetadataSessionKind(t *testing.T) {
	if got := metadataSessionKind("A1B2C3D4-E5F6-4789-AB12-34567890ABCD"); got != "uuid" {
		t.Fatalf("UUID 种类 = %q, want uuid", got)
	}
	if got := metadataSessionKind("-7123456789012345678"); got != "numeric" {
		t.Fatalf("数字 f.sid 种类 = %q, want numeric", got)
	}
	if got := metadataSessionKind(""); got != "empty" {
		t.Fatalf("空值种类 = %q, want empty", got)
	}
}
