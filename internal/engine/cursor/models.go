// models.go Cursor 的模型目录与选型。
//
// 目录来自三个一元 JSON 调用：AiService/AvailableModels（picker）、
// AgentService/GetUsableModels（账号实际可用的 id）与 scope:3 的完整目录
// （只补 picker 没有的 Anthropic 模型）。每个模型按上下文尺寸拆成
// <name>@<size> 一条；reasoning_effort 与 service_tier 在请求时映射到
// Cursor 自己的参数，不另立模型。
package cursor

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultContext = 200_000
	modelsKeep     = 10 * time.Minute // 目录缓存时长
	secondaryList  = 20 * time.Second // 两个辅助 RPC 的超时
	listRetry      = 5 * time.Minute  // 拉取失败后的退避
)

// levelRank 是 effort 档位从低到高的顺序。
var levelRank = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// effortParams 模型参数里表示思考强度的字段，按优先级取第一个。
var effortParams = []string{"effort", "reasoning_effort", "reasoning"}

// idEfforts 是 Cursor 自己的 id 里表示 effort 的词，extra-high 必须在 high 前匹配。
var idEfforts = [][2]string{
	{"extra-high", "xhigh"}, {"xhigh", "xhigh"}, {"minimal", "minimal"},
	{"none", "none"}, {"low", "low"}, {"medium", "medium"}, {"high", "high"}, {"max", "max"},
}

// pickerSkip 是 CLI 的模型选择器本身也会跳过的模型。
var pickerSkip = map[string]bool{
	"claude-4.5-haiku": true, "claude-4.5-haiku-thinking": true,
	"gemini-2.5-pro": true, "gemini-2.5-flash": true, "claude-haiku-4-5": true,
}

// pickerModel 是 AvailableModels 返回的一条模型。只保留选型用到的字段。
type pickerModel struct {
	Name            string   `json:"name"`
	ClientDisplay   string   `json:"clientDisplayName"`
	LegacySlugs     []string `json:"legacySlugs"`
	IDAliases       []string `json:"idAliases"`
	IsHidden        bool     `json:"isHidden"`
	IsChatOnly      bool     `json:"isChatOnly"`
	OnlySupportsCmd bool     `json:"onlySupportsCmdK"`
	SupportsAgent   *bool    `json:"supportsAgent"`
	SupportsNonMax  *bool    `json:"supportsNonMaxMode"`
	ContextLimit    int      `json:"contextTokenLimit"`
	ContextLimitMax int      `json:"contextTokenLimitForMaxMode"`
	Vendor          struct {
		ID string `json:"id"`
	} `json:"vendor"`
	ParamDefs []paramDef `json:"parameterDefinitions"`
	Variants  []variant  `json:"variants"`
}

type paramDef struct {
	ID   string `json:"id"`
	Type struct {
		Enum *struct {
			Values []paramValue `json:"values"`
		} `json:"enumParameter"`
		Bool *struct {
			Values []paramValue `json:"values"`
		} `json:"booleanParameter"`
	} `json:"parameterType"`
}

type paramValue struct {
	Value any `json:"value"`
}

type variant struct {
	LegacySlug     string         `json:"legacySlug"`
	DisplayName    string         `json:"displayName"`
	DisplayOutside string         `json:"displayNameOutsidePicker"`
	ParamValues    []variantParam `json:"parameterValues"`
	IsDefaultNon   bool           `json:"isDefaultNonMaxConfig"`
	IsDefaultMax   bool           `json:"isDefaultMaxConfig"`
	IsMaxMode      bool           `json:"isMaxMode"`
}

type variantParam struct {
	ID    string `json:"id"`
	Value any    `json:"value"`
}

// usableModel 是 GetUsableModels 返回的一条可用模型。
type usableModel struct {
	ModelID        string `json:"modelId"`
	DisplayModelID string `json:"displayModelId"`
	DisplayName    string `json:"displayName"`
	MaxMode        bool   `json:"maxMode"`
}

// entry 是对外提供的一条模型：同一模型的每个上下文尺寸一条。
type entry struct {
	id         string
	run        string // picker 里的模型名
	title      string
	name       string // 展示名
	context    int
	size       string // 上下文尺寸参数值，如 "300k"；没有尺寸时为空
	pid        string // effort 参数名，thinking 模型为 "thinking"
	levels     map[string]string
	fast       bool
	offersFast bool
	variants   []variant
	def        *variant
	partial    bool // 账号只被服务了部分变体
	model      pickerModel
	fam        []usableID
	ids        map[string]bool // 账号可用 id 全集，nil 表示没有可用列表
	usableOnly bool            // 只来自可用列表、picker 没有的家族
	mode       *modeInfo       // optimize_for 派生出的模式条目
}

// modeInfo 记录一个 optimize_for 模式条目从哪条基础条目派生。
type modeInfo struct {
	pid, value, base string
}

// usableID 是可用列表里的一条 id 拆解后的结果。
type usableID struct {
	id, effort, name string
	fast, maxMode    bool
}

// modelRequest 是一次请求最终发给 Cursor 的模型描述。
type modelRequest struct {
	id      string
	params  []paramPair
	maxMode bool
	err     error
}

type paramPair struct{ id, value string }

func cutSuffix(s, suffix string) (string, bool) {
	if strings.HasSuffix(s, suffix) && len(s) > len(suffix) {
		return s[:len(s)-len(suffix)], true
	}
	return s, false
}

// splitID 拆开一个 Cursor 自己的 id：家族与 effort（未指名时为空）。
// thinking 与 fast 归入家族，thinking 在 effort 前后都可能出现。
func splitID(id string) (family, effort string) {
	s := id
	fast, thinking := false, false
	if b, ok := cutSuffix(s, "-fast"); ok {
		s, fast = b, true
	}
	if b, ok := cutSuffix(s, "-thinking"); ok {
		s, thinking = b, true
	}
	for _, pair := range idEfforts {
		if b, ok := cutSuffix(s, "-"+pair[0]); ok {
			s, effort = b, pair[1]
			break
		}
	}
	if !thinking {
		if b, ok := cutSuffix(s, "-thinking"); ok {
			s, thinking = b, true
		}
	}
	if thinking {
		s += "-thinking"
	}
	if fast {
		s += "-fast"
	}
	return s, effort
}

func familyOf(id string) (family, effort string, fast bool) {
	family, effort = splitID(id)
	if b, ok := cutSuffix(family, "-fast"); ok {
		family, fast = b, true
	}
	return family, effort, fast
}

var sizePattern = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)([km])$`)

// tokensOf 把上下文尺寸值换成 token 数："300k" → 300000，"1m" → 1000000。
func tokensOf(value string) int {
	m := sizePattern.FindStringSubmatch(strings.TrimSpace(value))
	if m == nil {
		return 0
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	mul := 1000.0
	if strings.ToLower(m[2]) == "m" {
		mul = 1_000_000
	}
	return int(math.Round(n * mul))
}

func cleanName(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "​", "")), " ")
}

func valueString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		if t == math.Trunc(t) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	case json.Number:
		return t.String()
	default:
		return fmt.Sprint(v)
	}
}

// paramDefsOf 返回模型参数 id 到取值列表的映射。
func paramDefsOf(m pickerModel) map[string][]string {
	out := map[string][]string{}
	for _, d := range m.ParamDefs {
		if d.ID == "" {
			continue
		}
		var vs []paramValue
		switch {
		case d.Type.Enum != nil:
			vs = d.Type.Enum.Values
		case d.Type.Bool != nil:
			vs = d.Type.Bool.Values
		}
		vals := make([]string, 0, len(vs))
		for _, v := range vs {
			vals = append(vals, valueString(v.Value))
		}
		out[d.ID] = vals
	}
	return out
}

func valuesOf(v *variant) map[string]string {
	out := map[string]string{}
	if v == nil {
		return out
	}
	for _, p := range v.ParamValues {
		out[p.ID] = valueString(p.Value)
	}
	return out
}

// defaultVariant 是按名字请求时 CLI 选的变体：非 Max 默认，其次 Max 默认，再退第一个。
func defaultVariant(vs []variant) *variant {
	for i := range vs {
		if vs[i].IsDefaultNon {
			return &vs[i]
		}
	}
	for i := range vs {
		if vs[i].IsDefaultMax {
			return &vs[i]
		}
	}
	if len(vs) > 0 {
		return &vs[0]
	}
	return nil
}

// needsMax 判断一个变体是否只能在 Max Mode 下运行。
func needsMax(m pickerModel, v *variant) bool {
	if m.SupportsNonMax != nil && !*m.SupportsNonMax {
		return true
	}
	return v != nil && v.IsMaxMode
}

// effortsOf 返回模型支持的 effort 档位，键是档位名，值是参数原值。
func effortsOf(defs map[string][]string) (pid string, levels map[string]string) {
	levels = map[string]string{}
	for _, p := range effortParams {
		if len(defs[p]) > 0 {
			pid = p
			break
		}
	}
	if pid == "" {
		has := func(v string) bool {
			for _, x := range defs["thinking"] {
				if x == v {
					return true
				}
			}
			return false
		}
		if has("true") && has("false") {
			return "thinking", map[string]string{"none": "false", "high": "true"}
		}
		return "", levels
	}
	for _, v := range defs[pid] {
		l := v
		if v == "extra-high" {
			l = "xhigh"
		}
		for _, r := range levelRank {
			if r == l {
				levels[l] = v
				break
			}
		}
	}
	return pid, levels
}

// served 过滤出账号实际可用的变体；可用列表对这个模型一无所知时保留全部。
func served(m pickerModel, ids map[string]bool) []variant {
	vs := m.Variants
	if ids == nil {
		return vs
	}
	var got []variant
	hasSlug := false
	for _, v := range vs {
		if v.LegacySlug == "" || ids[v.LegacySlug] {
			got = append(got, v)
			if v.LegacySlug != "" {
				hasSlug = true
			}
		}
	}
	if hasSlug {
		return got
	}
	return vs
}

func familiesOf(listed []usableModel) map[string][]usableID {
	fams := map[string][]usableID{}
	for _, u := range listed {
		id := strings.TrimSpace(u.ModelID)
		if id == "" {
			continue
		}
		family, effort, fast := familyOf(id)
		fams[family] = append(fams[family], usableID{
			id: id, effort: effort, fast: fast, maxMode: u.MaxMode,
			name: cleanName(firstNonEmpty(u.DisplayName, id)),
		})
	}
	return fams
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// fromUsable 在一个家族里挑请求实际使用的 id。
func fromUsable(fam []usableID, effort string, fast bool) usableID {
	vs := filterUsable(fam, func(u usableID) bool { return u.fast == fast })
	if len(vs) == 0 {
		vs = fam
	}
	if effort == "off" {
		effort = "none"
	}
	if effort != "" {
		var levels []string
		for _, u := range vs {
			if u.effort != "" {
				levels = append(levels, u.effort)
			}
		}
		if at := fitEffort(effort, levels); at != "" {
			for _, u := range vs {
				if u.effort == at {
					return u
				}
			}
		}
	}
	for _, want := range []string{"", "medium"} {
		for _, u := range vs {
			if u.effort == want {
				return u
			}
		}
	}
	return vs[0]
}

func filterUsable(fam []usableID, keep func(usableID) bool) []usableID {
	var out []usableID
	for _, u := range fam {
		if keep(u) {
			out = append(out, u)
		}
	}
	return out
}

var effortWords = map[string][]string{
	"none": {"None"}, "minimal": {"Minimal"}, "low": {"Low"}, "medium": {"Medium"},
	"high": {"High"}, "xhigh": {"Extra High", "XHigh"}, "max": {"Max"},
}

// usableTitle 去掉展示名里表示 effort、fast 与 1M 的词，保留模型自己的名字。
func usableTitle(u usableID) string {
	ws := strings.Fields(u.name)
	cutLast := func(phrase string) bool {
		p := strings.Fields(strings.ToLower(phrase))
		for i := len(ws) - len(p); i >= 1; i-- {
			match := true
			for k, w := range p {
				if strings.ToLower(ws[i+k]) != w {
					match = false
					break
				}
			}
			if match {
				ws = append(ws[:i], ws[i+len(p):]...)
				return true
			}
		}
		return false
	}
	for _, p := range effortWords[u.effort] {
		if cutLast(p) {
			break
		}
	}
	if u.fast {
		cutLast("fast")
	}
	var kept []string
	for i, w := range ws {
		if i == 0 || !oneMWord.MatchString(w) {
			kept = append(kept, w)
		}
	}
	if len(kept) == 0 {
		return u.name
	}
	return strings.Join(kept, " ")
}

var oneMWord = regexp.MustCompile(`(?i)^\(?1m\)?$`)

// modelsOf 把 picker 转成对外条目：每个上下文尺寸一条，optimize_for 的每个值另成一条。
func modelsOf(picker []pickerModel, ids map[string]bool, listed []usableModel) []entry {
	var out []entry
	used := map[string]bool{}
	fams := familiesOf(listed)
	named := map[string]bool{}
	for _, m := range picker {
		if m.Name == "" {
			continue
		}
		named[m.Name] = true
		for _, x := range append(append([]string{}, m.LegacySlugs...), m.IDAliases...) {
			if x != "" {
				named[x] = true
			}
		}
		for _, v := range m.Variants {
			if v.LegacySlug != "" {
				named[v.LegacySlug] = true
			}
		}
	}
	for _, m := range picker {
		if m.Name == "" || m.IsHidden || m.IsChatOnly || m.OnlySupportsCmd || pickerSkip[m.Name] {
			continue
		}
		if m.SupportsAgent != nil && !*m.SupportsAgent {
			continue
		}
		defs := paramDefsOf(m)
		variants := served(m, ids)
		partial := len(variants) < len(m.Variants)
		has := func(pid, value string) bool {
			if !partial {
				return true
			}
			mentions := false
			for i := range variants {
				if _, ok := valuesOf(&variants[i])[pid]; ok {
					mentions = true
					break
				}
			}
			if !mentions {
				return true
			}
			for i := range variants {
				if valuesOf(&variants[i])[pid] == value {
					return true
				}
			}
			return false
		}
		def := defaultVariant(variants)
		pid, all := effortsOf(defs)
		levels := map[string]string{}
		for level, value := range all {
			if has(pid, value) {
				levels[level] = value
			}
		}
		own, _, _ := familyOf(slugOr(def, m.Name))
		bare := strings.TrimSuffix(own, "-thinking")
		fam := fams[own]
		if fam == nil {
			fam = fams[bare]
		}
		if fam == nil {
			fam = fams[bare+"-thinking"]
		}
		base := entry{
			run: m.Name, title: cleanName(firstNonEmpty(m.ClientDisplay, m.Name)),
			pid: pid, levels: levels, fast: len(defs["fast"]) > 0,
			variants: variants, def: def, partial: partial, model: m, fam: fam, ids: ids,
		}
		start := len(out)
		var contexts []string
		for _, c := range defs["context"] {
			if has("context", c) {
				contexts = append(contexts, c)
			}
		}
		if len(contexts) > 0 {
			for _, c := range contexts {
				id := m.Name + "@" + c
				if used[id] {
					continue
				}
				used[id] = true
				ctx := tokensOf(c)
				if ctx == 0 {
					ctx = defaultContext
				}
				out = append(out, withFast(base, id, base.title+" @ "+c, ctx, c))
			}
		} else if !used[m.Name] {
			used[m.Name] = true
			limit := m.ContextLimit
			if needsMax(m, def) && m.ContextLimitMax > 0 {
				limit = m.ContextLimitMax
			}
			if limit <= 0 {
				limit = defaultContext
			}
			id := m.Name
			if m.Name == "default" {
				id = "auto"
			}
			out = append(out, withFast(base, id, base.title, limit, ""))
		}
		for _, e := range out[start:] {
			for _, value := range defs["optimize_for"] {
				var selected []variant
				for i := range e.variants {
					have := valuesOf(&e.variants[i])
					if have["optimize_for"] == value && (e.size == "" || have["context"] == e.size) {
						selected = append(selected, e.variants[i])
					}
				}
				if len(selected) == 0 {
					continue
				}
				md := defaultVariant(selected)
				id := e.id + "-" + value
				if used[id] {
					continue
				}
				used[id] = true
				title := e.title + " " + value
				if md != nil {
					title = cleanName(firstNonEmpty(md.DisplayOutside, md.DisplayName, title))
				}
				name := title
				if e.size != "" {
					name += " @ " + e.size
				}
				derived := e
				derived.id, derived.name = id, name
				derived.variants, derived.def = selected, md
				derived.offersFast = fastAt(selected, e.size)
				derived.mode = &modeInfo{pid: "optimize_for", value: value, base: e.id}
				out = append(out, derived)
			}
		}
	}
	for family, fam := range fams {
		covered := named[family] || used[family]
		for _, u := range fam {
			if named[u.id] {
				covered = true
			}
		}
		if covered {
			continue
		}
		used[family] = true
		levels := map[string]string{}
		for _, u := range fam {
			for _, r := range levelRank {
				if u.effort == r {
					levels[u.effort] = u.effort
				}
			}
		}
		def := fromUsable(fam, "", false)
		title := usableTitle(def)
		out = append(out, entry{
			id: family, run: family, name: title, title: title,
			pid: "", levels: levels, fast: false, variants: nil, partial: false,
			model: pickerModel{Name: family}, fam: fam, ids: ids, usableOnly: true,
			context: defaultContext, offersFast: fastAtUsable(fam),
		})
	}
	return out
}

func slugOr(v *variant, fallback string) string {
	if v != nil && v.LegacySlug != "" {
		return v.LegacySlug
	}
	return fallback
}

func withFast(base entry, id, name string, context int, size string) entry {
	base.id, base.name, base.context, base.size = id, name, context, size
	base.offersFast = fastAt(base.variants, size)
	return base
}

func fastAt(vs []variant, size string) bool {
	for i := range vs {
		have := valuesOf(&vs[i])
		if have["fast"] == "true" && (size == "" || have["context"] == "" || have["context"] == size) {
			return true
		}
	}
	return false
}

func fastAtUsable(fam []usableID) bool {
	for _, u := range fam {
		if u.fast {
			return true
		}
	}
	return false
}

// nearest 返回与期望参数最接近的变体，上下文尺寸相同的优先。
func nearest(vs []variant, want map[string]string) *variant {
	var best *variant
	most := -1
	for i := range vs {
		have := valuesOf(&vs[i])
		n := 0
		for k, w := range want {
			if have[k] == w {
				n++
			}
		}
		if have["context"] == want["context"] {
			n += 100
		}
		if n > most {
			best, most = &vs[i], n
		}
	}
	return best
}

// pick 选出请求实际运行的变体：上下文尺寸、effort 与 fast 都对齐后，
// 取变体自己的 legacySlug 作为上游模型 id。
func pick(e entry, effort string, fast bool, seed *variant) modelRequest {
	if e.usableOnly {
		u := fromUsable(e.fam, effort, fast)
		return modelRequest{id: u.id, maxMode: u.maxMode}
	}
	want := map[string]string{}
	for k, v := range valuesOf(seed) {
		want[k] = v
	}
	if seed == nil {
		want = map[string]string{}
		for k, v := range valuesOf(e.def) {
			want[k] = v
		}
	}
	if e.size != "" {
		want["context"] = e.size
	}
	if effort == "off" {
		effort = "none"
	}
	if e.pid != "" && e.pid != "thinking" && effort == "none" && e.levels["none"] == "" {
		if _, ok := want["thinking"]; ok {
			want["thinking"] = "false"
		}
	} else if e.pid != "" {
		var keys []string
		for k := range e.levels {
			keys = append(keys, k)
		}
		at := ""
		if effort != "" {
			at = fitEffort(effort, keys)
		}
		if at != "" && e.levels[at] != "" {
			want[e.pid] = e.levels[at]
		}
		if seed == nil && e.pid != "thinking" {
			if _, ok := want["thinking"]; ok && at != "" {
				want["thinking"] = "true"
			}
		}
	}
	if e.fast {
		if fast {
			want["fast"] = "true"
		} else {
			want["fast"] = "false"
		}
	}
	same := func(v variant) bool {
		have := valuesOf(&v)
		seen := map[string]bool{}
		for k := range have {
			seen[k] = true
		}
		for k := range want {
			seen[k] = true
		}
		for k := range seen {
			h, hok := have[k]
			w, wok := want[k]
			if hok && wok && h != w {
				return false
			}
		}
		return true
	}
	var found *variant
	for i := range e.variants {
		if same(e.variants[i]) {
			found = &e.variants[i]
			break
		}
	}
	if found == nil && seed != nil {
		found = branch(e, want)
	}
	if found == nil && e.partial {
		found = nearest(e.variants, want)
	}
	merged := map[string]string{}
	for k, v := range want {
		merged[k] = v
	}
	if found != nil {
		for k, v := range valuesOf(found) {
			merged[k] = v
		}
	}
	var params []paramPair
	for k, v := range merged {
		params = append(params, paramPair{id: k, value: v})
	}
	maxMode := false
	if found != nil {
		maxMode = needsMax(e.model, found)
	} else {
		maxMode = needsMax(e.model, e.def) || (e.model.ContextLimit > 0 && tokensOf(e.size) > e.model.ContextLimit)
	}
	id := e.run
	if found != nil && found.LegacySlug != "" {
		id = found.LegacySlug
	} else if e.def != nil && e.def.LegacySlug != "" {
		id = e.def.LegacySlug
	}
	if e.ids != nil && !e.ids[id] && len(e.fam) > 0 {
		level := ""
		if e.pid != "" && e.pid != "thinking" {
			level = strings.ReplaceAll(want[e.pid], "extra-high", "xhigh")
		}
		u := fromUsable(e.fam, firstNonEmpty(effort, level), fast)
		return modelRequest{id: u.id, maxMode: maxMode || u.maxMode}
	}
	return modelRequest{id: id, params: params, maxMode: maxMode}
}

// branch 处理「指名的 id 在其余参数不变时没有对应 effort 变体」的情况，
// 退到同参数下最接近的 effort，而不是用默认变体配上自相矛盾的参数。
func branch(e entry, want map[string]string) *variant {
	if e.pid == "" || e.pid == "thinking" {
		return nil
	}
	level := func(x string) string {
		if x == "extra-high" {
			return "xhigh"
		}
		return x
	}
	named := false
	for i := range e.variants {
		if level(valuesOf(&e.variants[i])[e.pid]) == level(want[e.pid]) {
			named = true
			break
		}
	}
	def := valuesOf(e.def)
	if !named {
		onlyEffort := true
		for k, w := range want {
			if k == e.pid || k == "context" {
				continue
			}
			if d, ok := def[k]; ok && d != w {
				onlyEffort = false
			}
		}
		if onlyEffort {
			return nil
		}
	}
	var vs []variant
	for i := range e.variants {
		have := valuesOf(&e.variants[i])
		if _, ok := have[e.pid]; !ok {
			continue
		}
		ok := true
		for k, w := range want {
			if k == e.pid {
				continue
			}
			if h, exists := have[k]; exists && h != w {
				ok = false
				break
			}
		}
		if ok {
			vs = append(vs, e.variants[i])
		}
	}
	var levels []string
	for i := range vs {
		levels = append(levels, level(valuesOf(&vs[i])[e.pid]))
	}
	at := fitEffort(level(want[e.pid]), levels)
	if at == "" {
		return nil
	}
	for i := range vs {
		if level(valuesOf(&vs[i])[e.pid]) == at {
			return &vs[i]
		}
	}
	return nil
}

// fitEffort 返回模型已有档位里离请求最近的一个。ultra 视为 max；
// none 只有被明确请求时才返回，平局时偏向更高的档位。
func fitEffort(want string, levels []string) string {
	if want == "ultra" {
		want = "max"
	}
	if len(levels) == 0 || contains(levels, want) {
		return want
	}
	at := indexOf(levelRank, want)
	if at < 0 {
		return ""
	}
	best, dist := "", len(levelRank)
	for _, l := range levels {
		i := indexOf(levelRank, l)
		if i < 0 || l == "none" {
			continue
		}
		d := i - at
		if d < 0 {
			d = -d
		}
		if d < dist || (d == dist && i > indexOf(levelRank, best)) {
			best, dist = l, d
		}
	}
	return best
}

func contains(ss []string, s string) bool {
	return indexOf(ss, s) >= 0
}

func indexOf(ss []string, s string) int {
	for i, x := range ss {
		if x == s {
			return i
		}
	}
	return -1
}

// namedHit 是旧 id 解析回当前目录后的结果。
type namedHit struct {
	entry  entry
	seed   *variant
	effort string
	fast   bool
	max    bool // 请求的尺寸超过模型窗口，需要 Max Mode
}

// named 把一个目录里没有的旧 id 解析回当前模型：变体自己的 id、家族名、
// picker 名、可用列表家族，以及目录已不再提供的 @尺寸。
func named(raw []entry, id string) *namedHit {
	var models []entry
	seen := map[string]bool{}
	for _, e := range raw {
		if seen[e.model.Name] {
			continue
		}
		seen[e.model.Name] = true
		models = append(models, e)
	}
	at := func(e entry, v *variant) entry {
		size := ""
		if v != nil {
			size = valuesOf(v)["context"]
		}
		for _, x := range raw {
			if x.model.Name == e.model.Name && x.size == size {
				return x
			}
		}
		return e
	}
	as := func(e entry, vs []variant, effort string) *namedHit {
		seed := nearest(vs, valuesOf(e.def))
		return &namedHit{entry: at(e, seed), seed: seed, effort: effort, fast: valuesOf(seed)["fast"] == "true"}
	}
	for _, e := range models {
		var vs []variant
		for i := range e.variants {
			if e.variants[i].LegacySlug == id {
				vs = append(vs, e.variants[i])
			}
		}
		if len(vs) > 0 {
			return as(e, vs, "")
		}
	}
	family, effort := splitID(id)
	for _, e := range models {
		var vs []variant
		for i := range e.variants {
			if e.variants[i].LegacySlug == "" {
				continue
			}
			if f, _ := splitID(e.variants[i].LegacySlug); f == family {
				vs = append(vs, e.variants[i])
			}
		}
		if len(vs) > 0 {
			return as(e, vs, effort)
		}
	}
	for _, e := range models {
		if e.usableOnly {
			continue
		}
		for _, x := range append(append([]string{e.model.Name}, e.model.LegacySlugs...), e.model.IDAliases...) {
			if x == id {
				return &namedHit{entry: at(e, e.def)}
			}
		}
	}
	of, ofEffort, ofFast := familyOf(id)
	for _, e := range models {
		if !e.usableOnly {
			continue
		}
		for _, u := range e.fam {
			if u.id == id {
				return &namedHit{entry: e, effort: u.effort, fast: u.fast}
			}
		}
		if e.id == of {
			return &namedHit{entry: e, effort: ofEffort, fast: ofFast}
		}
	}
	loose := func(f string) string { return strings.TrimSuffix(f, "-thinking") }
	key := loose(of)
	for _, e := range models {
		if e.usableOnly {
			if loose(e.id) == key {
				return &namedHit{entry: e, effort: ofEffort, fast: ofFast}
			}
			continue
		}
		var vs []variant
		for i := range e.variants {
			if e.variants[i].LegacySlug == "" {
				continue
			}
			f, _, _ := familyOf(e.variants[i].LegacySlug)
			if loose(f) == key {
				vs = append(vs, e.variants[i])
			}
		}
		if len(vs) > 0 {
			return as(e, vs, ofEffort)
		}
	}
	if i := strings.LastIndex(id, "@"); i > 0 {
		base, size := id[:i], id[i+1:]
		want := tokensOf(size)
		var same []entry
		for _, e := range raw {
			if e.run == base && e.size != "" {
				same = append(same, e)
			}
		}
		if len(same) > 0 {
			near := same[0]
			for _, e := range same[1:] {
				if abs(tokensOf(e.size)-want) < abs(tokensOf(near.size)-want) {
					near = e
				}
			}
			return &namedHit{entry: near}
		}
		if old := named(raw, base); old != nil {
			var sizes []entry
			for _, e := range raw {
				if e.size != "" && e.model.Name == old.entry.model.Name {
					sizes = append(sizes, e)
				}
			}
			if old.entry.size != "" && len(sizes) > 0 {
				near := sizes[0]
				for _, e := range sizes[1:] {
					if abs(tokensOf(e.size)-want) < abs(tokensOf(near.size)-want) {
						near = e
					}
				}
				old.entry = near
				return old
			}
			old.max = old.entry.size == "" && want > old.entry.context
			return old
		}
	}
	return nil
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// request 决定一次请求发给 Cursor 的模型 id、参数与是否 Max Mode。
// 目录里没有的模式 id 直接 400 并列出可用模式，绝不原样上送。
func request(raw []entry, model, effort string, fast *bool) modelRequest {
	fastOn := false
	if fast != nil {
		fastOn = *fast
	}
	for _, e := range raw {
		if e.id == model {
			return pick(e, effort, fastOn, nil)
		}
	}
	bare := strings.Split(model, "@")[0]
	for _, e := range raw {
		if e.id == bare && model != e.id && e.size == "" {
			r := pick(e, effort, fastOn, nil)
			if tokensOf(model[strings.LastIndex(model, "@")+1:]) > e.context {
				r.maxMode = true
			}
			return r
		}
	}
	if old := named(raw, model); old != nil {
		eff, f := effort, fastOn
		if effort == "" {
			eff = old.effort
		}
		if fast == nil {
			f = old.fast
		}
		r := pick(old.entry, eff, f, old.seed)
		if old.max {
			r.maxMode = true
		}
		return r
	}
	var base *modeInfo
	baseLen := 0
	for i := range raw {
		m := raw[i].mode
		if m != nil && strings.HasPrefix(model, m.base+"-") && len(m.base) > baseLen {
			base, baseLen = m, len(m.base)
		}
	}
	if base != nil {
		has := []string{base.base}
		for _, e := range raw {
			if e.mode != nil && e.mode.base == base.base {
				has = append(has, e.id)
			}
		}
		return modelRequest{err: invalidRequest(fmt.Sprintf(
			"Cursor 没有模型 %q：%s 的 %s 模式只有 %s",
			model, base.base, base.pid, strings.Join(has, "、")))}
	}
	id := model
	if model == "auto" {
		id = "default"
	}
	return modelRequest{id: id}
}

// ---- 目录缓存 ----

// modelList 是一个 token 缓存的目录。
type modelList struct {
	at      time.Time
	raw     []entry
	partial bool
}

// catalog 按 token 哈希缓存模型目录，并发请求共享同一次拉取。
type catalog struct {
	mu       sync.Mutex
	lists    map[string]modelList
	inflight map[string]*fetchCall
	failed   map[string]time.Time
}

type fetchCall struct {
	done chan struct{}
	raw  []entry
	err  error
}

func newCatalog() *catalog {
	return &catalog{
		lists:    map[string]modelList{},
		inflight: map[string]*fetchCall{},
		failed:   map[string]time.Time{},
	}
}

func tokenHash(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

// listFor 返回请求选型用的目录。缓存未过期直接用；过期的先返回旧的并后台刷新；
// 拉取失败后 listRetry 内不再等待，返回空目录让 id 原样上送。
func (c *catalog) listFor(fetch func() ([]entry, error), tok string) []entry {
	h := tokenHash(tok)
	c.mu.Lock()
	had, ok := c.lists[h]
	switch {
	case ok && time.Since(had.at) < modelsKeep:
		c.mu.Unlock()
		return had.raw
	case ok:
		_, refreshing := c.inflight[h]
		if !refreshing {
			call := &fetchCall{done: make(chan struct{})}
			c.inflight[h] = call
			go c.run(h, call, fetch)
		}
		c.mu.Unlock()
		return had.raw
	}
	if failed, ok := c.failed[h]; ok && time.Since(failed) < listRetry {
		c.mu.Unlock()
		return nil
	}
	call := c.inflight[h]
	if call == nil {
		call = &fetchCall{done: make(chan struct{})}
		c.inflight[h] = call
		go c.run(h, call, fetch)
	}
	c.mu.Unlock()
	<-call.done
	if call.err != nil {
		return nil
	}
	return call.raw
}

// refresh 强制重新拉取并等待结果。
func (c *catalog) refresh(fetch func() ([]entry, error), tok string) ([]entry, error) {
	h := tokenHash(tok)
	call := &fetchCall{done: make(chan struct{})}
	c.mu.Lock()
	c.inflight[h] = call
	c.mu.Unlock()
	c.run(h, call, fetch)
	return call.raw, call.err
}

func (c *catalog) run(h string, call *fetchCall, fetch func() ([]entry, error)) {
	defer close(call.done)
	raw, err := fetch()
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.inflight, h)
	if err != nil {
		c.failed[h] = time.Now()
		call.err = err
		return
	}
	c.lists[h] = modelList{at: time.Now(), raw: raw}
	delete(c.failed, h)
	call.raw = raw
}

// autoEntry 判断一条条目是不是 Auto。
func autoEntry(id string) bool { return id == "auto" || id == "default" }

// cached 返回该 token 已缓存的目录，没有时返回 nil。不触发拉取。
func (c *catalog) cached(tok string) []entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	had, ok := c.lists[tokenHash(tok)]
	if !ok {
		return nil
	}
	return had.raw
}

// noID 标记一个无法命名的变体。这个值不会出现在可用列表里，
// 从而不会把猜不出 id 的变体当成账号能跑的。
const noID = "\x00no-id"

// paramLevel 取参数里第一个非空的 effort 档位，extra-high 记成 xhigh。
func paramLevel(p map[string]string) string {
	for _, k := range effortParams {
		if v := p[k]; v != "" {
			return strings.ReplaceAll(v, "extra-high", "xhigh")
		}
	}
	return ""
}

// idSlug 是一条 legacySlug 拆开后的家族、档位与是否 fast。
type idSlug struct {
	id, family, effort string
	fast               bool
}

// slugFor 给完整目录里没有 legacySlug 的变体补 id：取模型 legacySlugs 里
// 说明了该变体 effort（没有则任意档位）、thinking 与 fast 的那一条。
// 没有 effort 的 id 代表非 Max 默认变体的档位。一条都对不上或对上多条时返回空串，
// 绝不猜一个 Cursor 会拒绝的 id。
func slugFor(m pickerModel, v variant) string {
	if v.LegacySlug != "" {
		return v.LegacySlug
	}
	have := valuesOf(&v)
	effort := paramLevel(have)
	var slugs []idSlug
	for _, id := range m.LegacySlugs {
		if id == "" {
			continue
		}
		fam, eff, fast := familyOf(id)
		slugs = append(slugs, idSlug{id: id, family: fam, effort: eff, fast: fast})
	}
	says := func(s idSlug, at *string) bool {
		if at != nil && s.effort != *at {
			return false
		}
		if thinking, ok := have["thinking"]; ok && strings.HasSuffix(s.family, "-thinking") != (thinking == "true") {
			return false
		}
		if fast, ok := have["fast"]; ok && s.fast != (fast == "true") {
			return false
		}
		return true
	}
	var at *string
	if effort != "" {
		at = &effort
	}
	var hits []string
	for _, s := range slugs {
		if says(s, at) {
			hits = append(hits, s.id)
		}
	}
	if len(hits) == 0 && effort != "" {
		var def *variant
		for i := range m.Variants {
			if m.Variants[i].IsDefaultNon {
				def = &m.Variants[i]
				break
			}
		}
		if paramLevel(valuesOf(def)) == effort {
			hits = nil
			empty := ""
			for _, s := range slugs {
				if says(s, &empty) {
					hits = append(hits, s.id)
				}
			}
		}
	}
	if len(hits) == 1 {
		return hits[0]
	}
	return ""
}

// withSlugs 只留下模型自己定义了的参数，并给没有 id 的变体补上 slugFor 的结果。
// 补不出的变体用 noID，从而不会被当成账号可用的变体留在目录里。
func withSlugs(m pickerModel) pickerModel {
	defined := map[string]bool{}
	for _, d := range m.ParamDefs {
		if d.ID != "" {
			defined[d.ID] = true
		}
	}
	vs := make([]variant, 0, len(m.Variants))
	for _, v := range m.Variants {
		kept := v.ParamValues[:0:0]
		if v.ParamValues != nil {
			kept = make([]variantParam, 0, len(v.ParamValues))
		}
		for _, p := range v.ParamValues {
			if defined[p.ID] {
				kept = append(kept, p)
			}
		}
		v.ParamValues = kept
		vs = append(vs, v)
	}
	m.Variants = vs
	for i := range m.Variants {
		if m.Variants[i].LegacySlug != "" {
			continue
		}
		if s := slugFor(m, m.Variants[i]); s != "" {
			m.Variants[i].LegacySlug = s
		} else {
			m.Variants[i].LegacySlug = noID
		}
	}
	return m
}

// fromCatalog 取完整目录（AvailableModels scope 3）里 picker 没有的 Anthropic 模型。
// 隐藏、Auto、只能聊天或命令面板、不支持 agent、以及没有任何账号可用变体的都不要。
func fromCatalog(picker, catalog []pickerModel, ids map[string]bool) []pickerModel {
	have := map[string]bool{}
	for _, m := range picker {
		if m.Name != "" {
			have[m.Name] = true
		}
	}
	var out []pickerModel
	for _, m := range catalog {
		if m.Name == "" || have[m.Name] || m.IsHidden || m.Name == "default" {
			continue
		}
		if m.Vendor.ID != "MODEL_VENDOR_ID_ANTHROPIC" {
			continue
		}
		if m.IsChatOnly || m.OnlySupportsCmd || (m.SupportsAgent != nil && !*m.SupportsAgent) || pickerSkip[m.Name] {
			continue
		}
		full := withSlugs(m)
		for _, v := range full.Variants {
			if ids[v.LegacySlug] {
				out = append(out, full)
				break
			}
		}
	}
	return out
}
