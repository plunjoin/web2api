package provider

import (
	"bytes"
	"errors"
	"testing"

	"web2api/internal/engine"
)

const testVideoImageDataURI = "data:image/png;base64,aGVsbG8="

func TestAistudioStartImage(t *testing.T) {
	tests := []struct {
		name    string
		request engine.VideoRequest
		want    string
	}{
		{
			name:    "single unroled image is the first frame",
			request: engine.VideoRequest{Images: []engine.VideoImage{{URL: testVideoImageDataURI}}},
			want:    testVideoImageDataURI,
		},
		{
			name:    "explicit first frame wins",
			request: engine.VideoRequest{Images: []engine.VideoImage{{URL: testVideoImageDataURI, Role: engine.VideoRoleFirstFrame}}},
			want:    testVideoImageDataURI,
		},
		{
			name:    "single legacy image URL is the first frame",
			request: engine.VideoRequest{ImageURLs: []string{testVideoImageDataURI}},
			want:    testVideoImageDataURI,
		},
		{
			name: "first frame wins over other images",
			request: engine.VideoRequest{Images: []engine.VideoImage{
				{URL: testVideoImageDataURI, Role: engine.VideoRoleFirstFrame},
				{URL: "data:image/jpeg;base64,b3RoZXI=", Role: engine.VideoRoleReference},
			}},
			want: testVideoImageDataURI,
		},
		{
			name: "multiple references without a first frame are ignored",
			request: engine.VideoRequest{Images: []engine.VideoImage{
				{URL: testVideoImageDataURI, Role: engine.VideoRoleReference},
				{URL: "data:image/jpeg;base64,b3RoZXI=", Role: engine.VideoRoleReference},
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := aistudioStartImage(tt.request)
			if err != nil {
				t.Fatalf("aistudioStartImage() error = %v", err)
			}
			if tt.want == "" {
				if got != nil {
					t.Fatalf("aistudioStartImage() = %+v, want nil", got)
				}
				return
			}
			if got == nil || got.InlineData == nil {
				t.Fatalf("aistudioStartImage() = %+v, want inline image", got)
			}
			if got.InlineData.MIME != "image/png" || !bytes.Equal(got.InlineData.Data, []byte("hello")) {
				t.Fatalf("aistudioStartImage() inline = %s %q", got.InlineData.MIME, got.InlineData.Data)
			}
		})
	}
}

func TestAistudioStartImageRejectsUnsupportedURL(t *testing.T) {
	for _, ref := range []string{
		"https://example.com/frame.png",
		"data:image/png,not-base64",
	} {
		t.Run(ref, func(t *testing.T) {
			_, err := aistudioStartImage(engine.VideoRequest{
				Images: []engine.VideoImage{{URL: ref, Role: engine.VideoRoleFirstFrame}},
			})
			if !errors.Is(err, engine.ErrInvalidRequest) {
				t.Fatalf("aistudioStartImage(%q) error = %v, want ErrInvalidRequest", ref, err)
			}
		})
	}
}
