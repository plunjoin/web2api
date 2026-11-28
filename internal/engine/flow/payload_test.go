package flow

import "testing"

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
