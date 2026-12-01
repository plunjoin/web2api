// web2api：多引擎号池管理网关（Go 实现）
//
// Gemini Web：gemini.google.com 网页版原生逆向（Cookie 会话）
// AI Studio：aistudio.google.com 原生逆向（WAA go 后端）或 OpenAI 兼容上游
// 号池管理：SQLite 存储 + Web 管理台（/admin）+ REST 管理 API（/admin/api/*）
//   - API Key 分发 + 按维度用量统计，参考 sub2api 的平台形态。
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"web2api/internal/config"
	"web2api/internal/gateway"
	"web2api/internal/logging"
	"web2api/internal/provider"
	"web2api/internal/store"
	"web2api/internal/upgrade"
	"web2api/internal/version"
)

func main() {
	var (
		cfgPath          = flag.String("config", "config.yaml", "配置文件路径")
		verbose          = flag.Bool("v", false, "详细日志")
		importCookies    = flag.String("import-cookie-cache", "", "一次性导入旧 Cookie 缓存到 SQLite，导入后退出")
		upgradeContainer = flag.String("upgrade-container", "", "内部升级任务：待替换容器 ID")
		upgradeImage     = flag.String("upgrade-image", "", "内部升级任务：目标镜像 ID")
		upgradeJob       = flag.String("upgrade-job", "", "内部升级任务 ID")
		upgradeState     = flag.String("upgrade-state", "", "内部升级任务状态文件")
		upgradeSocket    = flag.String("upgrade-socket", "/var/run/docker.sock", "内部升级任务 Docker socket")
	)
	flag.Parse()
	if *upgradeContainer != "" {
		if *upgradeImage == "" || *upgradeJob == "" || *upgradeState == "" {
			log.Fatal("升级任务参数不完整")
		}
		if err := upgrade.RunHelper(*upgradeSocket, *upgradeContainer, *upgradeImage, *upgradeJob, *upgradeState); err != nil {
			log.Fatal(err)
		}
		return
	}

	// 1. 加载配置
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}

	// 2. 初始化日志系统（级别 / stdout / 文件轮转）
	logger := logging.New(logging.Options{
		Level:     cfg.Server.LogLevel,
		Dir:       cfg.Server.LogDir,
		MaxDays:   cfg.Server.LogMaxDays,
		MaxSizeMB: cfg.Server.LogMaxSizeMB,
		Console:   cfg.Server.LogConsole == nil || *cfg.Server.LogConsole,
	})
	defer logger.Close()
	if *verbose {
		logger.SetLevel(logging.LevelDebug)
	}
	logging.SetDefault(logger)
	slog.SetDefault(slog.New(logging.SlogHandler(logger)))
	logger.Printf("启动 web2api %s（日志级别 %s，目录 %s）", version.Get().Version, logger.Level(), cfg.Server.LogDir)

	// 3. 打开号池存储
	st, err := store.Open(cfg.Server.DBPath)
	if err != nil {
		logger.Fatalf("打开数据库失败: %v", err)
	}
	defer st.Close()
	if *importCookies != "" {
		count, err := st.ImportLegacyCookies(*importCookies)
		if err != nil {
			logger.Fatalf("导入 Cookie 会话失败: %v", err)
		}
		logger.Printf("已导入 %d 个 Cookie 会话到 SQLite", count)
		return
	}

	// 4. 构建引擎管理器并初始化
	mgr, err := provider.NewManager(cfg, st)
	if err != nil {
		logger.Fatalf("初始化引擎失败: %v", err)
	}
	defer mgr.Close()
	initCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := mgr.Init(initCtx); err != nil {
		logger.Printf("[warn] 引擎/号池部分初始化失败（可在管理台补配）: %v", err)
	}

	// 5. 启动网关（含管理台）
	srv, err := gateway.NewServer(mgr, st, cfg.Server.APIKeys, 0, 0, logger)
	if err != nil {
		logger.Fatalf("创建网关失败: %v", err)
	}
	srv.SetUpdater(upgrade.NewFromEnv(filepath.Dir(cfg.Server.DBPath)))
	settings, err := st.AdminSettings()
	if err != nil {
		logger.Fatalf("读取初始化状态失败: %v", err)
	}
	if settings == nil {
		logger.Printf("请打开 /admin，设置管理员邮箱、密码、昵称及 Redis 连接信息")
	}

	// 优雅关闭
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-stop
		logger.Println("收到退出信号，正在关闭...")
		ctx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = srv.Shutdown(ctx)
	}()

	if err := srv.Start(cfg.Server.Listen); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Fatalf("网关启动失败: %v", err)
	}
}
