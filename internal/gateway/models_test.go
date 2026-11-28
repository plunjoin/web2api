package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"web2api/internal/model"
	"web2api/internal/store"
)

func TestHandleModelsFiltersByKeyWhitelistAndHidesEngine(t *testing.T) {
	srv := &Server{mgr: newPublicCatalogManager(t)}
	info := store.KeyAuth{AllowedModels: []string{
		"gemini-3.1-flash-lite-image",
		"gemini-nano-banana-2.1",
	}}
	r := httptest.NewRequest(http.MethodGet, "/v1/models", nil).WithContext(
		context.WithValue(context.Background(), keyInfoCtx{}, info))
	w := httptest.NewRecorder()

	srv.handleModels(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var got struct {
		Object string            `json:"object"`
		Data   []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Object != "list" || len(got.Data) != 2 {
		t.Fatalf("unexpected response: %s", w.Body.String())
	}
	for _, raw := range got.Data {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		if _, ok := fields["engine"]; ok {
			t.Fatalf("engine leaked in /v1/models: %s", raw)
		}
		var id string
		_ = json.Unmarshal(fields["id"], &id)
		if !strings.Contains(w.Body.String(), id) {
			t.Fatalf("missing model %q", id)
		}
	}
	if strings.Contains(w.Body.String(), "hidden-model") {
		t.Fatalf("whitelisted-out model present: %s", w.Body.String())
	}
}

func TestHandleModelsWithoutKeyInfoShowsAllModels(t *testing.T) {
	srv := &Server{mgr: newPublicCatalogManager(t)}
	w := httptest.NewRecorder()
	srv.handleModels(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var got struct {
		Data []model.ModelInfo `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Data) != 3 {
		t.Fatalf("anonymous catalog = %d models, want 3", len(got.Data))
	}
}
