// video.go 长任务视频的跨引擎公共类型。
//
// 视频是「提交 → 轮询 → 下载」三段式，各家供应商的请求/响应结构完全不同
// （AI Studio 原生协议、Google Flow 协议、后续接入的第三方视频端点），
// 但网关层只关心这四件事：
//
//   - 提交任务（拿到一个 operation ID）
//   - 轮询任务状态（完成 / 失败 / 进行中）
//   - 下载成品文件
//   - 记住这个 operation 属于哪个账号
//
// 所以把「网关看得见」的那部分抽到这里：网关与 provider.Manager 只依赖
// engine 包的类型，具体引擎（aistudio / flow / …）自己实现 VideoEngine 接口。
package engine

import (
	"context"
	"io"
	"strings"
	"time"
)

// VideoFile 是视频任务的成品文件引用。
type VideoFile struct {
	// ID 文件 ID（引擎内部标识，用于下载）。
	ID string `json:"id"`
	// Name 文件名。
	Name string `json:"name,omitempty"`
	// MIME MIME 类型。
	MIME string `json:"mime,omitempty"`
}

// VideoRequest 是一次长任务视频请求。
//
// 字段都是供应商无关的：生成方式用 Mode 表达，档位用 Quality 表达，
// 参考素材用 Images 表达。具体上游认什么模型键、什么字段名，由各引擎
// 自己翻译。旧的 ImageURLs 仍接受，视为 role=reference 的参考图。
type VideoRequest struct {
	// Model 模型 ID（不带 models/ 前缀）。
	Model string
	// Prompt 提示词。
	Prompt string
	// Mode 生成方式：text_to_video（默认）/ image_to_video /
	// first_last_frame / extend。空值由引擎按有没有参考素材自行判断。
	Mode string
	// Quality 生成档位：lite / fast / quality。空值用模型默认档。
	Quality string
	// Count 结果数量；当前上游一般只支持 1。
	Count int
	// AspectRatio 画幅比例，如 16:9 / 9:16 / 1:1。
	AspectRatio string
	// DurationSeconds 时长（秒）。
	DurationSeconds int
	// Resolution 分辨率：360p / 720p / 1080p / 4k。
	Resolution string
	// Size 输出尺寸（部分引擎用「宽x高」表达分辨率）。
	Size string
	// AccountID 指定账号（空则由引擎自行选号）。
	AccountID string
	// Images 参考素材，按 Role 区分首帧、尾帧与参考图。
	Images []VideoImage
	// ImageURLs 旧的参考图写法，视为 role=reference。新请求用 Images。
	ImageURLs []string
	// Video 续写（extend）的源视频，URL 或 data URI。
	Video string
	// NegativePrompt 负面提示词。
	NegativePrompt string
	// Seed 随机种子；0 表示不指定。
	Seed int64
	// Audio 是否生成配套音频；nil 表示用模型默认。
	Audio *bool
	// Extra 供应商专有参数的透传，引擎不认识的键原样忽略。
	Extra map[string]any
}

// VideoImage 是视频请求里的一张参考素材。
type VideoImage struct {
	// URL 图片地址，http(s) 或 data URI。
	URL string
	// Role 用途：first_frame / last_frame / reference。空值视为 reference。
	Role string
}

// 参考素材的用途。
const (
	VideoRoleFirstFrame = "first_frame"
	VideoRoleLastFrame  = "last_frame"
	VideoRoleReference  = "reference"
)

// 视频生成方式。
const (
	VideoModeTextToVideo    = "text_to_video"
	VideoModeImageToVideo   = "image_to_video"
	VideoModeFirstLastFrame = "first_last_frame"
	VideoModeExtend         = "extend"
)

// ReferenceImages 汇总参考素材的地址：Images 在前，旧的 ImageURLs 在后。
func (r VideoRequest) ReferenceImages() []string {
	refs := make([]string, 0, len(r.Images)+len(r.ImageURLs))
	for _, image := range r.Images {
		if url := strings.TrimSpace(image.URL); url != "" {
			refs = append(refs, url)
		}
	}
	for _, url := range r.ImageURLs {
		if url = strings.TrimSpace(url); url != "" {
			refs = append(refs, url)
		}
	}
	return refs
}

// ImagesByRole 按用途取出参考素材地址。role 为空时返回全部。
func (r VideoRequest) ImagesByRole(role string) []string {
	var refs []string
	for _, image := range r.Images {
		url := strings.TrimSpace(image.URL)
		if url == "" {
			continue
		}
		got := strings.TrimSpace(image.Role)
		if got == "" {
			got = VideoRoleReference
		}
		if role == "" || got == role {
			refs = append(refs, url)
		}
	}
	return refs
}

// VideoOperation 是一次长任务视频的状态快照。
type VideoOperation struct {
	// ID operation ID（轮询用）。
	ID string
	// Done 任务是否已结束（成功或失败）。
	Done bool
	// File 成品文件；Done 且 File 非空表示成功。
	File *VideoFile
	// Model 模型 ID。
	Model string
	// Seconds 时长文案。
	Seconds string
	// Size 输出尺寸文案。
	Size string
	// Progress 完成进度，0 到 100；上游没给时为 0。
	Progress int
	// Error 任务失败时的原因；Done 且 File 为空时才有意义。
	Error *VideoError
	// CreatedAt 任务创建时间。
	CreatedAt time.Time
}

// VideoError 是视频任务失败的原因。
type VideoError struct {
	// Code 机器可读的错误码，如 content_policy / quota_exceeded。
	Code string
	// Message 面向人的说明。
	Message string
}

// MediaStream 是下载得到的媒体流。
type MediaStream struct {
	// Body 响应体，调用方负责关闭。
	Body io.ReadCloser
	// MIME MIME 类型。
	MIME string
	// Name 文件名。
	Name string
	// Size 字节数（0 表示未知）。
	Size int64
}

// VideoEngine 由能承接长任务视频的引擎实现。
//
// 方法名刻意与各引擎内部已有的同名方法错开（引擎内部叫 GenerateVideo /
// GetGenerateVideoOperation），这样适配层不用改动引擎内部的既有代码。
//
// 轮询与下载必须能定位到「当初提交任务的那个账号」：引擎要么自己记住
// operation → 账号的映射，要么用账号无关的凭证完成后续请求。
type VideoEngine interface {
	// SubmitVideo 提交一个视频生成任务，返回 operation ID。
	SubmitVideo(ctx context.Context, request VideoRequest) (VideoOperation, error)
	// PollVideo 查询任务状态。
	PollVideo(ctx context.Context, operationID string) (VideoOperation, error)
	// FetchVideoFile 下载成品文件。
	FetchVideoFile(ctx context.Context, fileID string) (MediaStream, error)
	// VideoCapabilities 声明模型接受的参数。model 为空时返回引擎的整体能力。
	// 不认识的模型返回零值，调用方据此判断该引擎接不了。
	VideoCapabilities(model string) VideoCapabilities
}

// VideoCapabilities 是一个视频模型接受的参数范围，全部供应商无关。
// 空切片表示该项不限或引擎没有声明；网关与文档据此告诉调用方可选值，
// 不需要知道背后是哪一家供应商。
type VideoCapabilities struct {
	// Modes 支持的生成方式：text_to_video / image_to_video /
	// first_last_frame / extend。
	Modes []string
	// Qualities 支持的档位：lite / fast / quality。
	Qualities []string
	// Seconds 支持的时长（秒）。
	Seconds []int
	// AspectRatios 支持的画幅：16:9 / 9:16 / 1:1。
	AspectRatios []string
	// Resolutions 支持的分辨率：360p / 720p / 1080p / 4k。
	Resolutions []string
	// MaxImages 参考图数量上限，0 表示不接受参考图。
	MaxImages int
	// SupportsAudio 是否能生成配套音频。
	SupportsAudio bool
	// SupportsSeed 是否接受随机种子。
	SupportsSeed bool
	// SupportsNegativePrompt 是否接受负面提示词。
	SupportsNegativePrompt bool
}
