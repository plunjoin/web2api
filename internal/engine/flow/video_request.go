// video_request.go 按请求参数选择视频的上游模型键、画幅与时长。
//
// 公开目录只列出基础模型；带 -landscape/-portrait 和 -4s/-8s 等后缀的旧 ID
// 仍可作为别名解析。seconds / aspect_ratio 会在同一家族内改写 ModelKey、
// ReferenceKey 和 ReferenceDuration，以匹配上游真正不同的键。
package flow

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"web2api/internal/engine"
)

// listedVideoModelIDs 是公开目录中的视频模型，顺序即 /v1/models 中的顺序。
//
// 档位、生成方式、画幅与时长都不编码进模型 ID：veo-3.1 用 quality 选
// lite / fast / quality，用 mode 选文生 / 图生 / 续写；omni 只有一个档位。
// 旧的 veo-3.1-lite、veo-3.1-fast-i2v、-4s-landscape 这类 ID 仍能解析，
// 但不再出现在目录里。
var listedVideoModelIDs = []string{
	"veo-3.1",
	"omni-1.1",
	"omni-1.2",
}

var (
	videoAspectSuffix   = regexp.MustCompile(`-(landscape|portrait)$`)
	videoDurationSuffix = regexp.MustCompile(`-(\d+)s$`)
	// videoTaskSuffix 是旧 ID 里编码的生成方式。
	videoTaskSuffix = regexp.MustCompile(`-(i2v|r2v|extend)$`)
	// videoTierSuffix 是旧 ID 里编码的档位。
	videoTierSuffix = regexp.MustCompile(`-(lite|fast|quality)$`)
)

// videoQualities 是 veo-3.1 家族的档位，quality 参数用这组取值。
var videoQualities = []string{"lite", "fast", "quality"}

// listedVideoModel 公开目录只列出基础视频模型。
func listedVideoModel(item videoModel) bool {
	want := normalizeModelID(item.ID)
	for _, id := range listedVideoModelIDs {
		if want == id {
			return true
		}
	}
	return false
}

// videoFamilyID 去掉画幅、时长、生成方式与档位后缀，得到家族模型 ID。
// veo-3.1-fast-i2v-8s-portrait 与 veo-3.1 同属一个家族。
func videoFamilyID(id string) string {
	id = videoVariantID(id)
	id = videoTaskSuffix.ReplaceAllString(id, "")
	id = videoTierSuffix.ReplaceAllString(id, "")
	return id
}

// videoVariantID 去掉画幅和时长后缀，保留档位与生成方式。
// omni 的旧 ID 带 -flash（omni-1.1-flash-8s-landscape），公开家族模型不带，
// 两者要落到同一个变体上，否则 omni-1.1 按时长查不到任何上游键。
func videoVariantID(id string) string {
	id = normalizeModelID(id)
	id = videoAspectSuffix.ReplaceAllString(id, "")
	id = videoDurationSuffix.ReplaceAllString(id, "")
	id = strings.TrimSuffix(id, "-flash")
	return id
}

// videoTierFromID 从旧 ID 里取出档位；家族模型本身不带档位。
func videoTierFromID(id string) string {
	match := videoTierSuffix.FindStringSubmatch(videoTaskSuffix.ReplaceAllString(videoVariantID(id), ""))
	if len(match) != 2 {
		return ""
	}
	return match[1]
}

// videoTaskFromID 从旧 ID 里取出生成方式；没有时是文生。
func videoTaskFromID(id string) string {
	match := videoTaskSuffix.FindStringSubmatch(videoVariantID(id))
	if len(match) != 2 {
		return ""
	}
	return match[1]
}

// videoDurationFromID 从模型 ID 的 -Ns 后缀解析时长；没有后缀时 ok=false。
func videoDurationFromID(id string) (int, bool) {
	id = normalizeModelID(id)
	id = videoAspectSuffix.ReplaceAllString(id, "")
	match := videoDurationSuffix.FindStringSubmatch(id)
	if len(match) != 2 {
		return 0, false
	}
	seconds, err := strconv.Atoi(match[1])
	if err != nil || seconds <= 0 {
		return 0, false
	}
	return seconds, true
}

// videoAspectToken 把画幅标准化为 LANDSCAPE / PORTRAIT / SQUARE。
func videoAspectToken(aspect string) string {
	normalized := strings.ToUpper(strings.TrimSpace(aspect))
	normalized = strings.ReplaceAll(normalized, "：", ":")
	normalized = strings.ReplaceAll(normalized, "/", ":")
	normalized = strings.ReplaceAll(normalized, " ", "")
	normalized = strings.TrimPrefix(normalized, "VIDEO_ASPECT_RATIO_")
	switch normalized {
	case "9:16", "PORTRAIT":
		return "PORTRAIT"
	case "1:1", "SQUARE":
		return "SQUARE"
	case "16:9", "LANDSCAPE":
		return "LANDSCAPE"
	default:
		return ""
	}
}

func videoAspectEnum(token string) string {
	switch videoAspectToken(token) {
	case "PORTRAIT":
		return "VIDEO_ASPECT_RATIO_PORTRAIT"
	case "SQUARE":
		return "VIDEO_ASPECT_RATIO_SQUARE"
	default:
		return "VIDEO_ASPECT_RATIO_LANDSCAPE"
	}
}

func parseVideoAspectToken(aspect string) (string, error) {
	if token := videoAspectToken(aspect); token != "" {
		return token, nil
	}
	return "", engine.InvalidRequest(fmt.Sprintf("不支持的视频宽高比 %q", aspect))
}

func lookupVideoVariant(family string, seconds int, aspect string) (videoModel, bool) {
	family = videoVariantID(family)
	for _, item := range videoModels {
		if videoVariantID(item.ID) != family {
			continue
		}
		sec, ok := videoDurationFromID(item.ID)
		if !ok {
			sec = 0
		}
		if sec != seconds {
			continue
		}
		if videoAspectToken(item.AspectRatio) != aspect {
			continue
		}
		return item, true
	}
	return videoModel{}, false
}

func lookupVideoVariantAnyAspect(family string, seconds int) (videoModel, bool) {
	for _, aspect := range []string{"LANDSCAPE", "PORTRAIT", "SQUARE"} {
		if item, ok := lookupVideoVariant(family, seconds, aspect); ok {
			return item, true
		}
	}
	return videoModel{}, false
}

// equivalentSuffixedDuration 若裸名条目与某条带时长后缀的条目使用完全相同的
// 上游键（含 ReferenceDuration），返回那个时长。例如 veo-3.1-fast 等于 8s
// landscape。Omni 裸名的 ReferenceDuration 是 15，与 8s 条目不同，因此不相等。
func equivalentSuffixedDuration(family string, base videoModel) int {
	family = videoVariantID(family)
	baseAspect := videoAspectToken(base.AspectRatio)
	for _, item := range videoModels {
		if videoVariantID(item.ID) != family {
			continue
		}
		sec, ok := videoDurationFromID(item.ID)
		if !ok || sec <= 0 {
			continue
		}
		if videoAspectToken(item.AspectRatio) != baseAspect {
			continue
		}
		if sameVideoKeys(item, base) {
			return sec
		}
	}
	return 0
}

func sameVideoKeys(a, b videoModel) bool {
	return a.ModelKey == b.ModelKey &&
		a.ReferenceKey == b.ReferenceKey &&
		a.ReferenceDuration == b.ReferenceDuration &&
		a.VideoType == b.VideoType
}

func supportedVideoSeconds(family string) []int {
	family = videoVariantID(family)
	seen := map[int]bool{}
	var out []int
	for _, item := range videoModels {
		if videoVariantID(item.ID) != family {
			continue
		}
		sec, hasDuration := videoDurationFromID(item.ID)
		if hasDuration {
			if !seen[sec] {
				seen[sec] = true
				out = append(out, sec)
			}
			continue
		}
		if item.ReferenceDuration > 0 && !seen[item.ReferenceDuration] {
			// 裸名若带有目录里没有对应 -Ns 后缀的默认时长（如 omni-1.1-flash 的 15），也列入可选值。
			if _, exists := lookupVideoVariantAnyAspect(family, item.ReferenceDuration); !exists {
				seen[item.ReferenceDuration] = true
				out = append(out, item.ReferenceDuration)
			}
		}
	}
	return out
}

func unsupportedVideoDurationError(id, family string, seconds int) error {
	supported := supportedVideoSeconds(family)
	if len(supported) == 0 {
		return engine.InvalidRequest(fmt.Sprintf("模型 %s 不支持时长 %d 秒", id, seconds))
	}
	parts := make([]string, 0, len(supported))
	for _, sec := range supported {
		parts = append(parts, strconv.Itoa(sec))
	}
	return engine.InvalidRequest(fmt.Sprintf("模型 %s 不支持时长 %d 秒（可选 %s）", id, seconds, strings.Join(parts, ", ")))
}

func resolveVideoVariant(family string, seconds int, aspect string, start videoModel) (videoModel, error) {
	family = videoVariantID(family)
	if item, ok := lookupVideoVariant(family, seconds, aspect); ok {
		return item, nil
	}

	// 裸名（seconds==0）改画幅：若裸名等价于某个带后缀时长，优先用那个时长
	// 在目标画幅下的 ModelKey（fast/quality 的 8s portrait 键不同）。
	if seconds == 0 {
		startAspect := videoAspectToken(start.AspectRatio)
		if base, ok := lookupVideoVariant(family, 0, startAspect); ok {
			if eq := equivalentSuffixedDuration(family, base); eq > 0 {
				if item, ok := lookupVideoVariant(family, eq, aspect); ok {
					return item, nil
				}
			}
			if item, ok := lookupVideoVariantAnyAspect(family, 0); ok {
				item.AspectRatio = videoAspectEnum(aspect)
				return item, nil
			}
			base.AspectRatio = videoAspectEnum(aspect)
			return base, nil
		}
		if item, ok := lookupVideoVariantAnyAspect(family, 0); ok {
			item.AspectRatio = videoAspectEnum(aspect)
			return item, nil
		}
	}

	// 显式时长在目录里没有 -Ns 条目，但裸名的 ReferenceDuration 正好是这个值
	//（omni-1.1-flash 请求 15 秒时走裸名的 8s 键 + refDur 15）。
	if seconds > 0 {
		if base, ok := lookupVideoVariantAnyAspect(family, 0); ok && base.ReferenceDuration == seconds {
			base.AspectRatio = videoAspectEnum(aspect)
			return base, nil
		}
		if item, ok := lookupVideoVariantAnyAspect(family, seconds); ok {
			item.AspectRatio = videoAspectEnum(aspect)
			return item, nil
		}
		return videoModel{}, unsupportedVideoDurationError(start.ID, family, seconds)
	}

	return videoModel{}, unsupportedVideoDurationError(start.ID, family, seconds)
}

func videoDefaultSeconds(item videoModel) int {
	if sec, ok := videoDurationFromID(item.ID); ok {
		return sec
	}
	if item.ReferenceDuration > 0 {
		return item.ReferenceDuration
	}
	if videoTaskFromID(item.ID) == "i2v" {
		return 6
	}
	return 8
}

// videoRequestVariant 按请求参数决定查哪条上游键。
//
// 档位来自 quality，没给就沿用模型 ID 自带的档位，veo-3.1 家族再缺省为 lite；
// 生成方式来自 mode，没给就沿用模型 ID 自带的方式。旧 ID（veo-3.1-fast-i2v
// 这类）因此在不传参数时仍解析到原来的键，家族模型则由参数选键。
func videoRequestVariant(id string, request engine.VideoRequest) (string, error) {
	family := videoFamilyID(id)
	tier := videoTierFromID(id)
	if quality := strings.ToLower(strings.TrimSpace(request.Quality)); quality != "" {
		if !knownVideoQuality(quality) {
			return "", engine.InvalidRequest(fmt.Sprintf("不支持的视频档位 %q（可选 %s）", quality, strings.Join(videoQualities, ", ")))
		}
		tier = quality
	}
	if tier == "" && family == "veo-3.1" {
		tier = "lite"
	}
	if tier != "" && family != "veo-3.1" {
		return "", engine.InvalidRequest(fmt.Sprintf("模型 %s 没有档位之分，不接受 quality", family))
	}

	task := videoTaskFromID(id)
	switch strings.ToLower(strings.TrimSpace(request.Mode)) {
	case "":
	case engine.VideoModeTextToVideo:
		task = ""
	case engine.VideoModeImageToVideo, engine.VideoModeFirstLastFrame:
		// 首尾帧与单帧走同一条图生路径：提交时按参考图张数区分 1 帧和 2 帧。
		task = "i2v"
	case engine.VideoModeExtend:
		task = "extend"
	default:
		return "", engine.InvalidRequest(fmt.Sprintf("不支持的视频生成方式 %q", request.Mode))
	}

	target := family
	if tier != "" {
		target += "-" + tier
	}
	if task != "" {
		target += "-" + task
	}
	return target, nil
}

func knownVideoQuality(quality string) bool {
	for _, item := range videoQualities {
		if item == quality {
			return true
		}
	}
	return false
}

// applyVideoRequest 用请求里的时长和画幅覆盖模型的默认值，并选对上游 ModelKey。
//
// DurationSeconds==0 或 AspectRatio 为空表示沿用别名/基础模型的默认值。
// 返回实际使用的时长（秒），供任务记录与计费。
func applyVideoRequest(item *videoModel, request engine.VideoRequest) (int, error) {
	if item == nil {
		return 0, errors.New("flow: 缺少视频模型")
	}
	if videoTaskFromID(item.ID) == "extend" ||
		strings.EqualFold(strings.TrimSpace(request.Mode), engine.VideoModeExtend) ||
		strings.TrimSpace(request.Video) != "" {
		return 0, engine.InvalidRequest("Flow 暂不支持视频续写（mode=extend / video）")
	}
	variant, err := videoRequestVariant(item.ID, request)
	if err != nil {
		return 0, err
	}
	startSeconds, hasSeconds := videoDurationFromID(item.ID)
	startAspect := videoAspectToken(item.AspectRatio)
	if startAspect == "" {
		startAspect = "LANDSCAPE"
	}

	wantSeconds := request.DurationSeconds
	if wantSeconds < 0 {
		return 0, engine.InvalidRequest(fmt.Sprintf("无效的视频时长 %d", wantSeconds))
	}
	wantAspect := startAspect
	if raw := strings.TrimSpace(request.AspectRatio); raw != "" {
		mapped, err := parseVideoAspectToken(raw)
		if err != nil {
			return 0, err
		}
		wantAspect = mapped
	}

	lookupSeconds := wantSeconds
	if lookupSeconds == 0 {
		if hasSeconds {
			lookupSeconds = startSeconds
		} else {
			lookupSeconds = 0
		}
	}

	resolved, err := resolveVideoVariant(variant, lookupSeconds, wantAspect, *item)
	if err != nil {
		return 0, err
	}
	id := item.ID
	display := item.DisplayName
	*item = resolved
	item.ID = id
	if listedVideoModel(videoModel{ID: id}) {
		item.DisplayName = display
	}
	item.AspectRatio = videoAspectEnum(wantAspect)

	seconds := wantSeconds
	if seconds == 0 {
		if lookupSeconds > 0 {
			seconds = lookupSeconds
		} else {
			seconds = videoDefaultSeconds(resolved)
		}
	}
	return seconds, nil
}
