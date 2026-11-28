// Command flowprobe 逐个探测 Flow 引擎的图片模型。
//
// 用法：flowprobe [模型ID...]；不带参数时探测目录里的全部图片模型。
//
// 测试路径是纯接口：凭据从 web2api 的 SQLite 号池里读（engine=flow 的第一个
// 启用账号），然后直接对 flow.google.com 发 HTTP 请求——引导页 GET、图片生成
// RPC（batchexecute）、媒体下载，全是 HTTP。浏览器不参与测试编排，它只在引擎
// 内部采 reCAPTCHA token（Flow 的硬依赖，token 要配合同一浏览器的 UA 提交）。
//
// 凭据只在进程内使用，不打印、不落盘。
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"web2api/internal/config"
	"web2api/internal/engine/flow"
	"web2api/internal/model"
)

func main() {
	dbPath := flag.String("db", "data/web2api.db", "web2api 数据库路径")
	prompt := flag.String("prompt", "a red apple on a wooden table", "生成提示词")
	timeout := flag.Int("timeout", 240, "单个模型超时（秒）")
	cookiesFile := flag.String("cookies", "", "改用这个文件里的 Cookie（浏览器导出的 JSON），而不是号池里的")
	flag.Parse()

	creds, label, err := loadFlowAccount(*dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取 Flow 账号失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("使用账号: %s\n", label)

	if *cookiesFile != "" {
		blob, err := os.ReadFile(*cookiesFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "读取 Cookie 文件失败: %v\n", err)
			os.Exit(1)
		}
		creds.Cookies = string(blob)
		fmt.Printf("改用 Cookie 文件: %s\n", *cookiesFile)
	}

	engine := newEngine(label, creds)
	defer engine.Close()
	if err := engine.AddAccount("probe", label, creds); err != nil {
		fmt.Fprintf(os.Stderr, "加入号池失败: %v\n", err)
		os.Exit(1)
	}

	targets := flag.Args()
	if len(targets) == 0 {
		for _, info := range engine.ListModels() {
			if info.Kind == model.KindImage {
				targets = append(targets, info.ID)
			}
		}
	}
	fmt.Printf("共 %d 个图片模型待测（直连 flow.google.com 接口）\n\n", len(targets))

	passed, failed := 0, 0
	for i, id := range targets {
		fmt.Printf("[%d/%d] %-46s ", i+1, len(targets), id)
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*timeout)*time.Second)
		res, err := engine.Chat(ctx, model.ChatRequest{
			Model:    id,
			Messages: []model.ChatMessage{{Role: "user", Content: *prompt}},
		})
		cancel()
		cost := time.Since(start).Round(time.Millisecond)
		if err != nil {
			failed++
			fmt.Printf("FAIL  (%v)  %v\n", cost, err)
			// 认证失败会把账号打进冷却，后续模型连尝试都不会发生。
			// 每个模型都单独建一个引擎实例，保证每个都真的打到上游。
			if strings.Contains(err.Error(), "登录认证失败") {
				engine.Close()
				engine = newEngine(label, creds)
				if addErr := engine.AddAccount("probe", label, creds); addErr != nil {
					fmt.Fprintf(os.Stderr, "重建引擎失败: %v\n", addErr)
				}
			}
			continue
		}
		size := 0
		mime := ""
		if idx := strings.Index(res.Text, ";base64,"); idx > 0 {
			mime = res.Text[:idx]
			size = len(res.Text) - idx - len(";base64,")
		}
		passed++
		fmt.Printf("PASS  (%v)  %s  %d B\n", cost, mime, size)
	}
	fmt.Printf("\n汇总: 通过 %d / 失败 %d / 共 %d\n", passed, failed, len(targets))
	if failed > 0 {
		os.Exit(1)
	}
}

func boolPtr(v bool) *bool { return &v }

// newEngine 建一个带单个账号的 Flow 引擎。
//
// 每个模型用独立实例：认证失败会让账号进冷却，共用一个引擎的话后面的模型
// 根本不会打到上游，看到的就只是「引擎不可用」而不是真实结果。
func newEngine(label string, creds flow.Credentials) *flow.Engine {
	headless := true
	warmup := 4.0
	return flow.New(config.FlowConfig{
		Enabled:       boolPtr(true),
		Proxy:         "",
		BrowserPath:   "",
		Headless:      &headless,
		WarmupSeconds: &warmup,
	}, nil)
}

// loadFlowAccount 从号池里读第一个启用的 Flow 账号凭据。
//
// 凭据只在进程内使用：不打印 Cookie 值，也不写回数据库。
func loadFlowAccount(dbPath string) (flow.Credentials, string, error) {
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(5000)", strings.ReplaceAll(dbPath, "\\", "/"))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return flow.Credentials{}, "", err
	}
	defer db.Close()
	row := db.QueryRow(`SELECT id, label, credentials FROM accounts WHERE engine='flow' AND enabled=1 ORDER BY id LIMIT 1`)
	var id int64
	var label, raw string
	if err := row.Scan(&id, &label, &raw); err != nil {
		return flow.Credentials{}, "", err
	}
	var creds flow.Credentials
	if err := json.Unmarshal([]byte(raw), &creds); err != nil {
		return flow.Credentials{}, "", err
	}
	if creds.Proxy == "" {
		fmt.Println("提示: 账号未配置独立代理")
	}
	return creds, fmt.Sprintf("%s(#%d)", label, id), nil
}
