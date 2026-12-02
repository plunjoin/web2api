package provider

import (
	"context"
	"errors"
	"testing"

	"web2api/internal/engine"
)

// musicFakeEngine 是一个实现了统一音乐规范（engine.MusicEngine）的假引擎。
//
// 它模拟「刚接进来的第三方音乐供应商」：只认中立请求字段，
// 不需要网关为它新增字段或端点——这就是统一规范钉住的东西。
type musicFakeEngine struct {
	*fakeEngine
	result *engine.MusicResult
	err    error
	got    engine.MusicRequest
	calls  int
}

func (f *musicFakeEngine) GenerateMusic(_ context.Context, req engine.MusicRequest) (*engine.MusicResult, error) {
	f.calls++
	f.got = req
	if f.err != nil {
		return nil, f.err
	}
	res := f.result
	if res == nil {
		res = &engine.MusicResult{}
	}
	return res, nil
}

// binaryMusicEngine 额外实现 engine.MusicBinaryFetcher：引擎能自己把音频取回来。
type binaryMusicEngine struct {
	*musicFakeEngine
}

func (b *binaryMusicEngine) FetchMusicAudio(_ context.Context, _ engine.MusicRequest, _ *engine.MusicResult, _ int) (engine.MusicAudio, error) {
	return engine.MusicAudio{Data: []byte("MP3"), MIME: "audio/mpeg", ClipCount: 1}, nil
}

func newMusicFake(name string, models ...string) *musicFakeEngine {
	return &musicFakeEngine{fakeEngine: &fakeEngine{name: name, ready: true, models: models}}
}

// 统一规范下，引擎收到的是中立请求：风格描述、歌词、时长、BPM、种子都是字段，
// 不需要为具体供应商加东西。
func TestGenerateMusicUsesNeutralRequest(t *testing.T) {
	seed := int64(42)
	fake := newMusicFake("musicco", "lyria-test")
	fake.result = &engine.MusicResult{Clips: []engine.MusicClip{{Index: 0, URL: "https://example.com/a.m4a"}}}
	m := newTestManager(fake)

	req, err := engine.ParseMusicRequest([]byte(`{"model":"lyria-test","prompt":"lofi piano","lyrics":"hello","bpm":90,"seed":42,"duration":90}`))
	if err != nil {
		t.Fatal(err)
	}
	res, err := m.GenerateMusic(context.Background(), req)
	if err != nil {
		t.Fatalf("GenerateMusic: %v", err)
	}
	if fake.calls != 1 {
		t.Fatalf("应调用 1 次引擎, got %d", fake.calls)
	}
	if fake.got.Prompt != "lofi piano" || fake.got.BPM != 90 || fake.got.DurationSeconds != 90 {
		t.Fatalf("引擎收到的中立请求不对: %+v", fake.got)
	}
	if fake.got.Seed == nil || *fake.got.Seed != seed {
		t.Fatalf("seed 没传下去: %+v", fake.got.Seed)
	}
	if len(res.Clips) != 1 || res.Clips[0].URL == "" {
		t.Fatalf("片段没原样返回: %+v", res.Clips)
	}
	// 网关要按引擎名归因用量，缺省时由 Manager 补上。
	if res.Engine != "musicco" {
		t.Fatalf("engine = %q, want musicco", res.Engine)
	}
}

// 上游真失败时换下一家；但参数错误换一家也一样，不该再试。
func TestGenerateMusicFailsOverButNotOnInvalidRequest(t *testing.T) {
	first := newMusicFake("first", "lyria-test")
	first.err = errors.New("上游返回 HTTP 503")
	second := newMusicFake("second", "lyria-test")
	second.result = &engine.MusicResult{Clips: []engine.MusicClip{{Index: 0, URL: "https://example.com/b.m4a"}}}
	m := newTestManager(first, second)

	req, err := engine.ParseMusicRequest([]byte(`{"model":"lyria-test","prompt":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	res, err := m.GenerateMusic(context.Background(), req)
	if err != nil {
		t.Fatalf("GenerateMusic: %v", err)
	}
	if res.Engine != "second" || first.calls != 1 || second.calls != 1 {
		t.Fatalf("应换到第二家: engine=%q first=%d second=%d", res.Engine, first.calls, second.calls)
	}

	first.calls, second.calls = 0, 0
	first.err = engine.InvalidRequest("缺少 prompt")
	_, err = m.GenerateMusic(context.Background(), req)
	if !errors.Is(err, engine.ErrInvalidRequest) {
		t.Fatalf("参数错误应原样返回, got %v", err)
	}
	if second.calls != 0 {
		t.Fatalf("参数错误不该换供应商, got %d", second.calls)
	}
}

// 没人声明这个模型：404 model_not_found，调用方不该当临时故障重试。
func TestGenerateMusicModelNotFound(t *testing.T) {
	m := newTestManager(newMusicFake("musicco", "lyria-test"))
	_, err := m.GenerateMusic(context.Background(), engine.MusicRequest{Model: "nobody-declares-this", Prompt: "x"})
	if !engine.IsModelNotFound(err) {
		t.Fatalf("应报 model_not_found, got %v", err)
	}
}

// 目录认领了模型但没有引擎会生成音乐：400 unsupported_endpoint，
// 并告诉调用方改走哪个端点。
func TestGenerateMusicUnsupportedEndpointWhenNoSupplierGenerates(t *testing.T) {
	chatOnly := &fakeEngine{name: "chatonly", ready: true, models: []string{"lyria-test"}}
	m := newTestManager(chatOnly)
	_, err := m.GenerateMusic(context.Background(), engine.MusicRequest{Model: "lyria-test", Prompt: "x"})
	if !engine.IsUnsupportedEndpoint(err) {
		t.Fatalf("应报 unsupported_endpoint, got %v", err)
	}
}

// 二进制响应：网关没有 http.Client，下载必须留在引擎里。
func TestMusicAudioFetcherFindsEngineThatCanFetch(t *testing.T) {
	binary := &binaryMusicEngine{musicFakeEngine: newMusicFake("musicco", "lyria-test")}
	m := newTestManager(binary)
	fetcher, ok := m.MusicAudioFetcher("lyria-test")
	if !ok {
		t.Fatal("应找到能取音频的引擎")
	}
	audio, err := fetcher.FetchMusicAudio(context.Background(), engine.MusicRequest{}, nil, -1)
	if err != nil {
		t.Fatal(err)
	}
	if len(audio.Data) == 0 || audio.MIME != "audio/mpeg" {
		t.Fatalf("音频字节不对: %+v", audio)
	}

	plain := newTestManager(newMusicFake("musicco", "lyria-test"))
	if _, ok := plain.MusicAudioFetcher("lyria-test"); ok {
		t.Fatal("不会下载音频的引擎不该被选中")
	}
}
