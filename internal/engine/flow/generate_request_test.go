package flow

import (
	"encoding/json"
	"testing"

	"web2api/internal/model"
)

func applyOn(t *testing.T, id string, req model.ChatRequest) (imageModel, int) {
	t.Helper()
	item, ok := findImageModel(id)
	if !ok {
		t.Fatalf("missing model %s", id)
	}
	aspect, err := imageAspectFromModel(item)
	if err != nil {
		t.Fatal(err)
	}
	if err := applyImageRequest(&req, &item, &aspect); err != nil {
		t.Fatalf("applyImageRequest: %v", err)
	}
	return item, aspect
}

func TestApplyImageRequestAcceptsDefault1K(t *testing.T) {
	item, aspect := applyOn(t, "gemini-3.1-flash-image-landscape", model.ChatRequest{
		Model:     "gemini-3.1-flash-image-landscape",
		ImageSize: "1K",
	})
	if item.Upsample != "" {
		t.Fatalf("1K must clear upsample, got %q", item.Upsample)
	}
	if aspect != aspectImageLandscape {
		t.Fatalf("aspect = %d, want landscape %d", aspect, aspectImageLandscape)
	}
}

func TestApplyImageRequest1KOnFourKAliasClearsUpsample(t *testing.T) {
	item, aspect := applyOn(t, "gemini-3.1-flash-image-landscape-4k", model.ChatRequest{
		Model:     "gemini-3.1-flash-image-landscape-4k",
		ImageSize: "1K",
	})
	if item.Upsample != "" {
		t.Fatalf("explicit 1K on -4k alias must not upsample, got %q", item.Upsample)
	}
	if aspect != aspectImageLandscape {
		t.Fatalf("aspect = %d, want landscape", aspect)
	}
}

func TestApplyImageRequestApplies2KWithoutCatalogSwap(t *testing.T) {
	item, _ := applyOn(t, "gemini-3.1-flash-image-landscape", model.ChatRequest{
		Model:     "gemini-3.1-flash-image-landscape",
		ImageSize: "2K",
	})
	if item.Upsample != "UPSAMPLE_IMAGE_RESOLUTION_2K" {
		t.Fatalf("2K should set upsample in place, got %q (id=%s)", item.Upsample, item.ID)
	}
}

func TestApplyImageRequestBaseModelHonorsAspectAnd1K(t *testing.T) {
	extra, _ := json.Marshal(map[string]string{
		"aspect_ratio": "16:9",
		"image_size":   "1K",
	})
	item, aspect := applyOn(t, "gemini-3.1-flash-image", model.ChatRequest{
		Model:     "gemini-3.1-flash-image",
		ImageSize: "1K",
		Extra:     extra,
	})
	if item.Upsample != "" {
		t.Fatalf("1K must not upsample, got %q", item.Upsample)
	}
	if aspect != aspectImageLandscape {
		t.Fatalf("aspect = %d, want landscape %d", aspect, aspectImageLandscape)
	}
}

func TestApplyImageRequestCamelCaseExtra(t *testing.T) {
	extra, _ := json.Marshal(map[string]string{
		"imageSize":   "1K",
		"aspectRatio": "9:16",
	})
	item, aspect := applyOn(t, "gemini-3.1-flash-image", model.ChatRequest{
		Model: "gemini-3.1-flash-image",
		Extra: extra,
	})
	if item.Upsample != "" {
		t.Fatalf("camelCase 1K should clear upsample, got %q", item.Upsample)
	}
	if aspect != aspectImagePortrait {
		t.Fatalf("aspect = %d, want portrait %d", aspect, aspectImagePortrait)
	}
}

func TestApplyImageRequestLowercaseSize(t *testing.T) {
	item, _ := applyOn(t, "gemini-3.1-flash-image", model.ChatRequest{
		Model:     "gemini-3.1-flash-image",
		ImageSize: "2k",
	})
	if item.Upsample != "UPSAMPLE_IMAGE_RESOLUTION_2K" {
		t.Fatalf("lowercase 2k should upsample, got %q", item.Upsample)
	}
}
