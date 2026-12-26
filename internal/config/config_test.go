package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
	// 传入不存在的路径，验证纯默认值加载与校验通过
	cfg, err := LoadFromEnvFile(filepath.Join(t.TempDir(), "nonexistent.env"))
	if err != nil {
		t.Fatalf("默认配置加载失败: %v", err)
	}

	if cfg.Server.Addr != ":8080" {
		t.Errorf("期望默认 Addr=:8080, 实际=%s", cfg.Server.Addr)
	}
	if cfg.Redis.Addr != "localhost:16379" {
		t.Errorf("期望默认 Redis Addr=localhost:16379, 实际=%s", cfg.Redis.Addr)
	}
	if cfg.Sandbox.Image != "agent-manim-sandbox:v1" {
		t.Errorf("期望默认沙箱镜像=agent-manim-sandbox:v1, 实际=%s", cfg.Sandbox.Image)
	}
	if cfg.Sandbox.MaxConcurrency != 4 {
		t.Errorf("期望默认并发上限=4, 实际=%d", cfg.Sandbox.MaxConcurrency)
	}
	if !cfg.Flags.EnableRepair || !cfg.Flags.EnableDeterministicAudit || !cfg.Flags.EnableVLM || !cfg.Flags.EnableHybridMemory || !cfg.Flags.EnableEvolution || !cfg.Flags.EnableJev {
		t.Errorf("期望默认主链路 FeatureFlags 全开, 实际=%+v", cfg.Flags)
	}
	if cfg.Flags.EnableTTS {
		t.Errorf("期望默认 EnableTTS=false, 实际=true")
	}
}

func TestLoadFromDotEnvAndEnvPrecedence(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	content := `
# 注释行测试
SERVER_ADDR=":9090"
SANDBOX_QL_TIMEOUT=30s
STRONG_LLM_MODEL='qwen3-32b'
ENABLE_JEV=false
ENABLE_VLM=false
ENABLE_DETERMINISTIC_AUDIT=false
ENABLE_TTS=true
`
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatalf("写入临时 .env 失败: %v", err)
	}

	// 系统环境变量应覆盖 .env 中的同名键
	t.Setenv("SERVER_ADDR", ":18080")
	t.Setenv("ENABLE_VLM", "true")

	cfg, err := LoadFromEnvFile(envPath)
	if err != nil {
		t.Fatalf("加载 .env 失败: %v", err)
	}

	if cfg.Server.Addr != ":18080" {
		t.Errorf("系统环境变量未覆盖 .env：期望 :18080, 实际 %s", cfg.Server.Addr)
	}
	if cfg.Sandbox.QLTimeout != 30*time.Second {
		t.Errorf("期望 QLTimeout=30s, 实际 %v", cfg.Sandbox.QLTimeout)
	}
	if cfg.StrongLLM.Model != "qwen3-32b" {
		t.Errorf("期望去引号后 StrongLLM.Model=qwen3-32b, 实际 %q", cfg.StrongLLM.Model)
	}
	if cfg.Flags.EnableJev {
		t.Errorf("期望 EnableJev=false, 实际 true")
	}
	if !cfg.Flags.EnableVLM {
		t.Errorf("系统环境变量应覆盖 ENABLE_VLM 为 true")
	}
	if cfg.Flags.EnableDeterministicAudit {
		t.Errorf("期望 EnableDeterministicAudit=false, 实际 true")
	}
	if !cfg.Flags.EnableTTS {
		t.Errorf("期望 EnableTTS=true, 实际 false")
	}
}

func TestLoadValidationErrors(t *testing.T) {
	t.Setenv("SANDBOX_MAX_CONCURRENCY", "0")
	t.Setenv("MAX_REPAIR_ROUNDS", "-1")

	_, err := LoadFromEnvFile("")
	if err == nil {
		t.Fatal("非法配置应返回校验错误，但实际返回 nil")
	}
}

func TestMergeEnvironIgnoresWindowsCmdDriveVars(t *testing.T) {
	merged := make(map[string]string)
	mergeEnviron(merged, []string{
		`=E:=E:\project\agent-manim`,
		`=C:=C:\Users\ry`,
		`SERVER_ADDR=:19080`,
	})

	if _, hasEmpty := merged[""]; hasEmpty {
		t.Fatal("不应保留 Windows cmd.exe 盘符变量切出的空键名")
	}
	cfg, err := parseMergedConfig(merged)
	if err != nil {
		t.Fatalf("含 Windows cmd 盘符环境变量时解析不应失败: %v", err)
	}
	if cfg.Server.Addr != ":19080" {
		t.Errorf("期望 Addr=:19080，实际=%s", cfg.Server.Addr)
	}
}
