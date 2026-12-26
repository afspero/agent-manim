// Package config 负责加载应用配置与 Feature Flag 开关。
// 使用 godotenv 读取 .env + caarlos0/env 通过 struct tag 自动绑定结构体，
// 优先级：系统环境变量 > .env 文件 > envDefault 默认值。
package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/joho/godotenv"
)

// Config 为全局根配置结构体；envPrefix 会自动给子结构体字段名加上统一前缀。
type Config struct {
	Server     ServerConfig
	Postgres   PostgresConfig
	Redis      RedisConfig
	MinIO      MinIOConfig
	Sandbox    SandboxConfig
	Governance GovernanceConfig

	// 各角色模型端点（OpenAI 兼容，切换云端旗舰或本地 35B 只改 .env）
	StrongLLM ModelEndpoint `envPrefix:"STRONG_LLM_"`
	LightLLM  ModelEndpoint `envPrefix:"LIGHT_LLM_"`
	VLM       ModelEndpoint `envPrefix:"VLM_"`
	Embedding ModelEndpoint `envPrefix:"EMBEDDING_"`
	Jev       JevConfig     `envPrefix:"JEV_"`

	// 全链路功能开关（支撑六组消融实验与上游异常降级）
	Flags FeatureFlags
}

type ServerConfig struct {
	Addr string `env:"SERVER_ADDR" envDefault:":8080"`
}

type PostgresConfig struct {
	DSN string `env:"POSTGRES_DSN" envDefault:"postgres://agent_manim:agent_manim_dev@localhost:15432/agent_manim?sslmode=disable"`
}

type RedisConfig struct {
	Addr     string `env:"REDIS_ADDR" envDefault:"localhost:16379"`
	Password string `env:"REDIS_PASSWORD"`
	DB       int    `env:"REDIS_DB" envDefault:"0"`
}

type MinIOConfig struct {
	Endpoint  string `env:"MINIO_ENDPOINT" envDefault:"localhost:19000"`
	AccessKey string `env:"MINIO_ACCESS_KEY" envDefault:"minioadmin"`
	SecretKey string `env:"MINIO_SECRET_KEY" envDefault:"minioadmin123"`
	Bucket    string `env:"MINIO_BUCKET" envDefault:"agent-manim"`
	UseSSL    bool   `env:"MINIO_USE_SSL" envDefault:"false"`
}

type SandboxConfig struct {
	Image          string        `env:"SANDBOX_IMAGE" envDefault:"agent-manim-sandbox:v1"`
	MaxConcurrency int           `env:"SANDBOX_MAX_CONCURRENCY" envDefault:"4"`
	QLTimeout      time.Duration `env:"SANDBOX_QL_TIMEOUT" envDefault:"45s"`
	QHTimeout      time.Duration `env:"SANDBOX_QH_TIMEOUT" envDefault:"150s"`
	CPUs           string        `env:"SANDBOX_CPUS" envDefault:"1.5"`
	Memory         string        `env:"SANDBOX_MEMORY" envDefault:"2g"`
	PIDsLimit      int           `env:"SANDBOX_PIDS_LIMIT" envDefault:"64"`
}

type GovernanceConfig struct {
	MaxRepairRounds  int `env:"MAX_REPAIR_ROUNDS" envDefault:"3"`
	MaxTokensPerTask int `env:"MAX_TOKENS_PER_TASK" envDefault:"50000"`
	RateLimitPerMin  int `env:"RATE_LIMIT_PER_MIN" envDefault:"10"`
}

type ModelEndpoint struct {
	BaseURL string        `env:"BASE_URL" envDefault:"https://api.openai.com/v1"`
	APIKey  string        `env:"API_KEY"`
	Model   string        `env:"MODEL"`
	Timeout time.Duration `env:"TIMEOUT" envDefault:"120s"`
}

type JevConfig struct {
	BaseURL string        `env:"BASE_URL"`
	APIKey  string        `env:"API_KEY"`
	Timeout time.Duration `env:"TIMEOUT" envDefault:"5s"`
}

type FeatureFlags struct {
	EnableRepair             bool `env:"ENABLE_REPAIR" envDefault:"true"`
	EnableDeterministicAudit bool `env:"ENABLE_DETERMINISTIC_AUDIT" envDefault:"true"`
	EnableVLM                bool `env:"ENABLE_VLM" envDefault:"true"`
	EnableHybridMemory       bool `env:"ENABLE_HYBRID_MEMORY" envDefault:"true"`
	EnableEvolution          bool `env:"ENABLE_EVOLUTION" envDefault:"true"`
	EnableJev                bool `env:"ENABLE_JEV" envDefault:"true"`
	EnableTTS                bool `env:"ENABLE_TTS" envDefault:"false"`
}

// Load 从默认 .env（若存在）与环境变量加载并校验配置。
func Load() (*Config, error) {
	return LoadFromEnvFile(".env")
}

// LoadFromEnvFile 读取指定 .env 并合并系统环境变量（不污染进程全局环境，方便并发单测）。
func LoadFromEnvFile(envFile string) (*Config, error) {
	merged := make(map[string]string)

	// 1. 先读 .env 文件（不存在时忽略）
	if envFile != "" {
		fileVals, err := godotenv.Read(envFile)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("读取 %s 失败: %w", envFile, err)
		}
		for k, v := range fileVals {
			if k != "" {
				merged[k] = v
			}
		}
	}

	// 2. 再叠加上系统环境变量（覆盖同名 .env 配置）
	// 过滤空键名：Windows cmd.exe 会注入 "=E:=E:\path" 这类隐藏盘符变量，
	// 若不跳过 k==""，merged[""] 会导致 caarlos0/env 误把所有无 tag 嵌套结构体当作标量解析。
	mergeEnviron(merged, os.Environ())

	// 3. 按 struct tag 自动解析并填默认值
	return parseMergedConfig(merged)
}

func mergeEnviron(dst map[string]string, environ []string) {
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			dst[k] = v
		}
	}
}

func parseMergedConfig(merged map[string]string) (*Config, error) {
	cfg, err := env.ParseAsWithOptions[Config](env.Options{Environment: merged})
	if err != nil {
		return nil, fmt.Errorf("解析配置失败: %w", err)
	}

	// 4. 补齐各角色默认模型名
	if cfg.StrongLLM.Model == "" {
		cfg.StrongLLM.Model = "gpt-4o"
	}
	if cfg.LightLLM.Model == "" {
		cfg.LightLLM.Model = "gpt-4o-mini"
	}
	if cfg.VLM.Model == "" {
		cfg.VLM.Model = "gpt-4o-mini"
	}
	if cfg.Embedding.Model == "" {
		cfg.Embedding.Model = "text-embedding-3-small"
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Validate 启动期快速失败校验，拦截明显非法的数值配置。
func (c *Config) Validate() error {
	if c.Sandbox.MaxConcurrency <= 0 || c.Sandbox.PIDsLimit <= 0 {
		return errors.New("SANDBOX_MAX_CONCURRENCY 与 SANDBOX_PIDS_LIMIT 必须大于 0")
	}
	if c.Governance.MaxRepairRounds < 0 || c.Governance.MaxTokensPerTask <= 0 || c.Governance.RateLimitPerMin <= 0 {
		return errors.New("治理参数配置非法（MAX_REPAIR_ROUNDS>=0，Token 与限流必须>0）")
	}
	return nil
}
