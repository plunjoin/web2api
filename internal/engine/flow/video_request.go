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

// listedVideoModelIDs 是公开目录中的基础视频模型，顺序即 /v1/models 中的顺序。
// 画幅用 aspect_ratio，时长用 seconds；旧的带后缀 ID 仍是别名。
var listedVideoModelIDs = []string{
	"veo-3.1-lite",
	"veo-3.1-fast",
	"veo-3.1-quality",
	"omni-1.1-flash",
	"omni-1.2-flash",
	"veo-3.1-lite-i2v",
	"veo-3.1-fast-i2v",
	"veo-3.1-quality-i2v",
	"veo-3.1-lite-r2v",
	"veo-3.1-fast-r2v",
	"veo-3.1-lite-extend",
	"veo-3.1-fast-extend",
	"veo-3.1-quality-extend",
}

var (
	videoAspectSuffix   = regexp.MustCompile(`-(landscape|portrait)$`)
	videoDurationSuffix = regexp.MustCompile(`-(\d+)s$`)
)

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

// videoFamilyID 去掉画幅和时长后缀，得到基础模型 ID。
func videoFamilyID(id string) string {
	id = normalizeModelID(id)
	id = videoAspectSuffix.ReplaceAllString(id, "")
	id = videoDurationSuffix.ReplaceAllString(id, "")
	return id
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
	return "", fmt.Errorf("flow: 不支持的视频宽高比 %q", aspect)
}

func lookupVideoVariant(family string, seconds int, aspect string) (videoModel, bool) {
	family = normalizeModelID(family)
	for _, item := range videoModels {
		if videoFamilyID(item.ID) != family {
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
	baseAspect := videoAspectToken(base.AspectRatio)
	for _, item := range videoModels {
		if videoFamilyID(item.ID) != family {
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
	seen := map[int]bool{}
	var out []int
	for _, item := range videoModels {
		if videoFamilyID(item.ID) != family {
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
		return fmt.Errorf("flow: 模型 %s 不支持时长 %d 秒", id, seconds)
	}
	parts := make([]string, 0, len(supported))
	for _, sec := range supported {
		parts = append(parts, strconv.Itoa(sec))
	}
	return fmt.Errorf("flow: 模型 %s 不支持时长 %d 秒（可选 %s）", id, seconds, strings.Join(parts, ", "))
}

func resolveVideoVariant(family string, seconds int, aspect string, start videoModel) (videoModel, error) {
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
	if strings.HasSuffix(videoFamilyID(item.ID), "-i2v") {
		return 6
	}
	return 8
}

// applyVideoRequest 用请求里的时长和画幅覆盖模型的默认值，并选对上游 ModelKey。
//
// DurationSeconds==0 或 AspectRatio 为空表示沿用别名/基础模型的默认值。
// 返回实际使用的时长（秒），供任务记录与计费。
func applyVideoRequest(item *videoModel, request engine.VideoRequest) (int, error) {
	if item == nil {
		return 0, errors.New("flow: 缺少视频模型")
	}
	family := videoFamilyID(item.ID)
	startSeconds, hasSeconds := videoDurationFromID(item.ID)
	startAspect := videoAspectToken(item.AspectRatio)
	if startAspect == "" {
		startAspect = "LANDSCAPE"
	}

	wantSeconds := request.DurationSeconds
	if wantSeconds < 0 {
		return 0, fmt.Errorf("flow: 无效的视频时长 %d", wantSeconds)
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

	resolved, err := resolveVideoVariant(family, lookupSeconds, wantAspect, *item)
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
