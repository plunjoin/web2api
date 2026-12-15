package cursor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"web2api/internal/engine"
)

func TestFitEffort(t *testing.T) {
	levels := []string{"low", "high", "max"}
	if got := fitEffort("high", levels); got != "high" {
		t.Fatalf("exact = %q", got)
	}
	if got := fitEffort("ultra", levels); got != "max" {
		t.Fatalf("ultra = %q", got)
	}
	if got := fitEffort("ultra", []string{"low", "high"}); got != "high" {
		t.Fatalf("ultra without max = %q", got)
	}
	// 平局取更高的档：low 与 high 离 medium 一样远。
	if got := fitEffort("medium", []string{"low", "high"}); got != "high" {
		t.Fatalf("tie = %q", got)
	}
	// none 只有被点名时才返回，不参与就近。
	if got := fitEffort("low", []string{"none", "max"}); got != "max" {
		t.Fatalf("none skipped = %q", got)
	}
	if got := fitEffort("none", []string{"none", "max"}); got != "none" {
		t.Fatalf("none exact = %q", got)
	}
	if got := fitEffort("nope", levels); got != "" {
		t.Fatalf("unknown = %q", got)
	}
}

func TestRequestSelectsEffortAndMaxMode(t *testing.T) {
	raw := modelsOf([]pickerModel{mustPicker(t, `{
		"name": "thinker",
		"clientDisplayName": "Thinker",
		"contextTokenLimit": 200000,
		"parameterDefinitions": [{
			"id": "effort",
			"parameterType": {"enumParameter": {"values": [
				{"value": "low"}, {"value": "high"}, {"value": "max"}
			]}}
		}],
		"variants": [
			{"legacySlug": "thinker-low", "isDefaultNonMaxConfig": true, "parameterValues": [{"id": "effort", "value": "low"}]},
			{"legacySlug": "thinker-high", "parameterValues": [{"id": "effort", "value": "high"}]},
			{"legacySlug": "thinker-max", "isMaxMode": true, "parameterValues": [{"id": "effort", "value": "max"}]}
		]
	}`)}, nil, nil)

	high := request(raw, "thinker", "high", nil)
	if high.err != nil || high.id != "thinker-high" || high.maxMode {
		t.Fatalf("high = %+v", high)
	}
	ultra := request(raw, "thinker", "ultra", nil)
	if ultra.err != nil || ultra.id != "thinker-max" || !ultra.maxMode {
		t.Fatalf("ultra = %+v", ultra)
	}

	bare := modelsOf([]pickerModel{mustPicker(t, `{
		"name": "claude", "clientDisplayName": "Claude", "contextTokenLimit": 200000,
		"variants": [{"legacySlug": "claude", "isDefaultNonMaxConfig": true}]
	}`)}, nil, nil)
	over := request(bare, "claude@1m", "", nil)
	if over.err != nil || over.id != "claude" || !over.maxMode {
		t.Fatalf("@1m = %+v", over)
	}
	under := request(bare, "claude@1k", "", nil)
	if under.err != nil || under.maxMode {
		t.Fatalf("@1k = %+v", under)
	}
}

func TestRequestAutoAndUnknownMode(t *testing.T) {
	raw := modelsOf([]pickerModel{mustPicker(t, `{
		"name": "composer",
		"clientDisplayName": "Composer",
		"parameterDefinitions": [{
			"id": "optimize_for",
			"parameterType": {"enumParameter": {"values": [
				{"value": "speed"}, {"value": "quality"}
			]}}
		}],
		"variants": [
			{"legacySlug": "composer", "isDefaultNonMaxConfig": true, "parameterValues": [{"id": "optimize_for", "value": "speed"}]},
			{"legacySlug": "composer-q", "parameterValues": [{"id": "optimize_for", "value": "quality"}]}
		]
	}`)}, nil, nil)

	auto := request(raw, "auto", "", nil)
	if auto.err != nil || auto.id != "default" {
		t.Fatalf("auto = %+v", auto)
	}
	passed := request(raw, "no-such", "", nil)
	if passed.err != nil || passed.id != "no-such" {
		t.Fatalf("unknown id should pass through, got %+v", passed)
	}

	bad := request(raw, "composer-turbo", "", nil)
	if bad.err == nil {
		t.Fatal("unknown mode produced no error")
	}
	if !errors.Is(bad.err, engine.ErrInvalidRequest) {
		t.Fatalf("not ErrInvalidRequest: %v", bad.err)
	}
	se, ok := isStatus(bad.err)
	if !ok || se.HTTPStatus() != 400 {
		t.Fatalf("status = %+v", se)
	}
	msg := bad.err.Error()
	for _, part := range []string{"composer-turbo", "composer、composer-speed、composer-quality", "optimize_for"} {
		if !strings.Contains(msg, part) {
			t.Fatalf("error %q missing %q", msg, part)
		}
	}
}

func TestSlugForAndWithSlugs(t *testing.T) {
	model := pickerModel{
		Name:        "sonnet",
		LegacySlugs: []string{"sonnet-low", "sonnet-high"},
		ParamDefs:   []paramDef{enumParam("effort", "low", "high")},
	}
	empty := variant{}
	if got := slugFor(model, empty); got != "" {
		t.Fatalf("empty effort matching two slugs = %q", got)
	}
	model.LegacySlugs = []string{"sonnet-low"}
	if got := slugFor(model, empty); got != "sonnet-low" {
		t.Fatalf("empty effort matching one slug = %q", got)
	}

	high := variant{ParamValues: []variantParam{{ID: "effort", Value: "high"}}}
	model.LegacySlugs = []string{"sonnet-low", "sonnet-high"}
	if got := slugFor(model, high); got != "sonnet-high" {
		t.Fatalf("exact effort = %q", got)
	}
	model.LegacySlugs = []string{"sonnet-high", "sonnet-high-fast"}
	if got := slugFor(model, high); got != "" {
		t.Fatalf("two hits = %q", got)
	}

	// 变体档位等于非 Max 默认变体时，退回去匹配没有档位的 id。
	defaulted := pickerModel{
		LegacySlugs: []string{"sonnet"},
		Variants: []variant{
			{IsDefaultNon: true, ParamValues: []variantParam{{ID: "effort", Value: "high"}}},
		},
	}
	if got := slugFor(defaulted, high); got != "sonnet" {
		t.Fatalf("default-effort fallback = %q", got)
	}
	if got := slugFor(defaulted, variant{ParamValues: []variantParam{{ID: "effort", Value: "low"}}}); got != "" {
		t.Fatalf("non-default effort = %q", got)
	}

	filled := withSlugs(pickerModel{
		LegacySlugs: []string{"sonnet-high"},
		ParamDefs:   []paramDef{enumParam("effort", "high")},
		Variants: []variant{{
			ParamValues: []variantParam{
				{ID: "effort", Value: "high"},
				{ID: "context", Value: "300k"},
			},
		}},
	})
	if len(filled.Variants) != 1 || filled.Variants[0].LegacySlug != "sonnet-high" {
		t.Fatalf("slug not filled: %+v", filled.Variants)
	}
	if valuesOf(&filled.Variants[0])["context"] != "" || valuesOf(&filled.Variants[0])["effort"] != "high" {
		t.Fatalf("undefined param kept: %+v", filled.Variants[0].ParamValues)
	}

	named := withSlugs(pickerModel{
		LegacySlugs: []string{"sonnet-high"},
		ParamDefs:   []paramDef{enumParam("effort", "low", "high")},
		Variants:    []variant{{ParamValues: []variantParam{{ID: "effort", Value: "low"}}}},
	})
	if named.Variants[0].LegacySlug != noID {
		t.Fatalf("unnameable = %q", named.Variants[0].LegacySlug)
	}
}

func TestFromCatalogFiltersAnthropic(t *testing.T) {
	no := false
	picker := []pickerModel{{Name: "already"}}
	catalog := []pickerModel{
		{Name: "already", Vendor: vendor("MODEL_VENDOR_ID_ANTHROPIC"), Variants: []variant{{LegacySlug: "already"}}},
		{Name: "hidden", IsHidden: true, Vendor: vendor("MODEL_VENDOR_ID_ANTHROPIC"), Variants: []variant{{LegacySlug: "hidden"}}},
		{Name: "default", Vendor: vendor("MODEL_VENDOR_ID_ANTHROPIC"), Variants: []variant{{LegacySlug: "default"}}},
		{Name: "chat", IsChatOnly: true, Vendor: vendor("MODEL_VENDOR_ID_ANTHROPIC"), Variants: []variant{{LegacySlug: "chat"}}},
		{Name: "cmd", OnlySupportsCmd: true, Vendor: vendor("MODEL_VENDOR_ID_ANTHROPIC"), Variants: []variant{{LegacySlug: "cmd"}}},
		{Name: "claude-4.5-haiku", Vendor: vendor("MODEL_VENDOR_ID_ANTHROPIC"), Variants: []variant{{LegacySlug: "claude-4.5-haiku"}}},
		{Name: "openai-model", Vendor: vendor("MODEL_VENDOR_ID_OPENAI"), Variants: []variant{{LegacySlug: "openai-model"}}},
		{Name: "no-agent", SupportsAgent: &no, Vendor: vendor("MODEL_VENDOR_ID_ANTHROPIC"), Variants: []variant{{LegacySlug: "no-agent"}}},
		{Name: "unlisted", Vendor: vendor("MODEL_VENDOR_ID_ANTHROPIC"), Variants: []variant{{LegacySlug: "unlisted"}}},
		{Name: "kept", Vendor: vendor("MODEL_VENDOR_ID_ANTHROPIC"), Variants: []variant{{LegacySlug: "kept"}}},
		{Name: "nil-agent", Vendor: vendor("MODEL_VENDOR_ID_ANTHROPIC"), Variants: []variant{{LegacySlug: "nil-agent"}}},
	}
	got := fromCatalog(picker, catalog, map[string]bool{"kept": true, "nil-agent": true, "already": true, "unlisted": false})
	var names []string
	for _, m := range got {
		names = append(names, m.Name)
	}
	if strings.Join(names, ",") != "kept,nil-agent" {
		t.Fatalf("kept = %v", names)
	}
}

func TestPartialCatalogKeepsCachedList(t *testing.T) {
	tok := "token-1"
	picker := `{"models":[{"name":"keep","clientDisplayName":"Keep","variants":[{"legacySlug":"keep","isDefaultNonMaxConfig":true}]}]}`
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(r.URL.Path, "GetUsableModels"):
			return jsonResponse(500, `{"code":"unavailable","message":"down"}`), nil
		case strings.Contains(string(body), `"scope":3`):
			return jsonResponse(500, `{"code":"unavailable","message":"down"}`), nil
		default:
			return jsonResponse(200, picker), nil
		}
	})
	client := &apiClient{token: tok, version: defaultVersion, http: &http.Client{Transport: rt}}

	e := New("cursor", "", "", nil)
	at := time.Now().Add(-2 * time.Minute).UTC()
	e.catalog.lists[tokenHash(tok)] = modelList{at: at, raw: []entry{{id: "keep"}, {id: "gone"}}}

	_, err := e.catalog.refresh(func() ([]entry, error) {
		return e.fetchList(context.Background(), client)
	}, tok)
	if err == nil || !strings.Contains(err.Error(), "目录刷新不完整，沿用已有目录") {
		t.Fatalf("refresh = %v", err)
	}
	cached := e.catalog.lists[tokenHash(tok)]
	if !cached.at.Equal(at) {
		t.Fatalf("timestamp changed: %s -> %s", at, cached.at)
	}
	if len(cached.raw) != 2 || cached.raw[0].id != "keep" || cached.raw[1].id != "gone" {
		t.Fatalf("cached = %+v", cached.raw)
	}

	// 第一次没有旧目录时，残缺拉取仍然入缓存。
	fresh := New("cursor", "", "", nil)
	raw, err := fresh.catalog.refresh(func() ([]entry, error) {
		return fresh.fetchList(context.Background(), client)
	}, tok)
	if err != nil {
		t.Fatalf("first fetch = %v", err)
	}
	if len(raw) != 1 || raw[0].id != "keep" {
		t.Fatalf("first list = %+v", raw)
	}
	if got := fresh.catalog.cached(tok); len(got) != 1 || got[0].id != "keep" {
		t.Fatalf("stored = %+v", got)
	}
}

func TestDropsIDs(t *testing.T) {
	if dropsIDs(nil, []entry{{id: "a"}}) {
		t.Fatal("empty old list is not a drop")
	}
	if dropsIDs([]entry{{id: "a"}}, []entry{{id: "a"}, {id: "b"}}) {
		t.Fatal("superset is not a drop")
	}
	if !dropsIDs([]entry{{id: "a"}, {id: "b"}}, []entry{{id: "a"}}) {
		t.Fatal("missing id was not reported")
	}
}

func mustPicker(t *testing.T, raw string) pickerModel {
	t.Helper()
	var m pickerModel
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func enumParam(id string, values ...string) paramDef {
	d := paramDef{ID: id}
	vals := make([]paramValue, len(values))
	for i, v := range values {
		vals[i] = paramValue{Value: v}
	}
	d.Type.Enum = &struct {
		Values []paramValue `json:"values"`
	}{Values: vals}
	return d
}

func vendor(id string) struct {
	ID string `json:"id"`
} {
	return struct {
		ID string `json:"id"`
	}{ID: id}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Status:     http.StatusText(code),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}
