package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/afspero/agent-manim/internal/api"
	"github.com/afspero/agent-manim/internal/config"
	"github.com/afspero/agent-manim/internal/sandbox"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load()
	if err != nil {
		logger.Error("加载配置失败", "err", err)
		os.Exit(1)
	}

	cwd, err := os.Getwd()
	if err != nil {
		logger.Error("获取当前工作目录失败", "err", err)
		os.Exit(1)
	}

	webDir := filepath.Join(cwd, "web")
	outputRoot := filepath.Join(cwd, "outputs")
	if err := os.MkdirAll(outputRoot, 0o755); err != nil {
		logger.Error("创建项目输出目录失败", "dir", outputRoot, "err", err)
		os.Exit(1)
	}

	studio := api.NewStudioServer(cfg, webDir, outputRoot)

	// 启动时自动清理可能因上次异常退出残留的沙箱孤儿容器
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if n, err := sandbox.NewRunner(cfg.Sandbox).CleanupOrphans(bootCtx); err == nil && n > 0 {
		logger.Info("启动时已自动清理历史残留沙箱容器", "count", n)
	}
	bootCancel()

	httpServer := &http.Server{
		Addr:              cfg.Server.Addr,
		Handler:           studio.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	displayURL := cfg.Server.Addr
	if strings.HasPrefix(displayURL, ":") {
		displayURL = "http://localhost" + displayURL
	} else if !strings.HasPrefix(displayURL, "http") {
		displayURL = "http://" + displayURL
	}

	logger.Info("agent-manim 创作台已启动",
		"url", displayURL,
		"web_dir", webDir,
		"output_dir", outputRoot,
	)

	errCh := make(chan error, 1)
	go func() {
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		if err != nil {
			logger.Error("HTTP 服务异常退出", "err", err)
			os.Exit(1)
		}
	case sig := <-sigCh:
		logger.Info("收到退出信号，正在优雅关闭服务并清理活跃沙箱...", "signal", sig.String())
		studio.CancelAll()

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)

		if n, err := sandbox.NewRunner(cfg.Sandbox).CleanupOrphans(shutdownCtx); err == nil && n > 0 {
			logger.Info("已清理残留沙箱容器", "count", n)
		}
		logger.Info("服务已安全退出")
	}
}
