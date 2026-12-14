package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

type Config struct {
	AppEnv    string
	Auth      AuthConfig
	Postgres  PostgresConfig
	Redis     RedisConfig
	Match     MatchConfig
	Log       LogConfig
	Telemetry TelemetryConfig
	Gateway   GatewayConfig
	Judge     JudgeConfig
	Reaper    ReaperConfig
}

type PostgresConfig struct {
	DSN string
}

type RedisConfig struct {
	URL  string
	Addr string
}

type MatchConfig struct {
	Duration                   time.Duration
	SubmissionDispatchInterval time.Duration
	SubmissionReenqueueAfter   time.Duration
}

type LogConfig struct {
	Level  string
	Format string
}

type TelemetryConfig struct {
	MetricsAddr    string
	TracesEndpoint string
	LogsEndpoint   string
}

type GatewayConfig struct {
	Addr      string
	JWTSecret string
}

type AuthConfig struct {
	TokenTTL time.Duration
}

const (
	JudgeExecutorDocker     = "docker"
	JudgeExecutorKubernetes = "kubernetes"
)

type JudgeConfig struct {
	Concurrency        int
	MaxCodeBytes       int64
	MaxOutputBytes     int64
	CompileTimeout     time.Duration
	TestTimeout        time.Duration
	TotalTimeout       time.Duration
	CleanupTimeout     time.Duration
	AttemptLease       time.Duration
	NanoCPUs           int64
	MemoryBytes        int64
	MemorySwapBytes    int64
	PIDLimit           int64
	WorkspaceBytes     int64
	TmpfsBytes         int64
	PythonImage        string
	CPPImage           string
	JavaImage          string
	SandboxRuntime     string
	Executor           string
	K8sNamespace       string
	K8sRuntimeClass    string
	K8sNodeSelector    map[string]string
	K8sTolerationKey   string
	K8sTolerationValue string
}

type ReaperConfig struct {
	Interval      time.Duration
	MaxAttempts   int
	StreamMinIdle time.Duration
	BatchSize     int
}

const judgeSetupMargin = 5 * time.Second

func (c JudgeConfig) Validate() error {
	if c.Concurrency <= 0 {
		return fmt.Errorf("JUDGE_CONCURRENCY must be positive")
	}
	if c.MaxCodeBytes < 64<<10 || c.MaxOutputBytes <= 0 {
		return fmt.Errorf("judge code limit must accept the 64 KiB protocol maximum and output limit must be positive")
	}
	if c.CompileTimeout <= 0 || c.TestTimeout <= 0 || c.TotalTimeout <= 0 || c.CleanupTimeout <= 0 {
		return fmt.Errorf("judge timeouts must be positive")
	}
	if c.CompileTimeout > c.TotalTimeout || c.TestTimeout > c.TotalTimeout {
		return fmt.Errorf("judge stage timeouts must not exceed the total timeout")
	}
	if c.AttemptLease <= c.TotalTimeout+2*c.CleanupTimeout+judgeSetupMargin {
		return fmt.Errorf("JUDGE_ATTEMPT_LEASE must cover total timeout, kill, cleanup, and setup margin")
	}
	if c.NanoCPUs <= 0 || c.MemoryBytes <= 0 || c.PIDLimit <= 0 || c.WorkspaceBytes <= 0 || c.TmpfsBytes <= 0 {
		return fmt.Errorf("judge resource limits must be positive")
	}
	if c.MemorySwapBytes < c.MemoryBytes {
		return fmt.Errorf("JUDGE_MEMORY_SWAP_BYTES must be at least JUDGE_MEMORY_BYTES")
	}
	if c.PythonImage == "" || c.CPPImage == "" || c.JavaImage == "" {
		return fmt.Errorf("judge image references must not be empty")
	}
	switch c.Executor {
	case "", JudgeExecutorDocker:
	case JudgeExecutorKubernetes:
		if c.K8sNamespace == "" {
			return fmt.Errorf("JUDGE_K8S_NAMESPACE is required when JUDGE_EXECUTOR=kubernetes")
		}
		if c.K8sRuntimeClass == "" {
			return fmt.Errorf("JUDGE_K8S_RUNTIME_CLASS is required when JUDGE_EXECUTOR=kubernetes")
		}
	default:
		return fmt.Errorf("JUDGE_EXECUTOR must be %q or %q", JudgeExecutorDocker, JudgeExecutorKubernetes)
	}
	return nil
}

func (c ReaperConfig) Validate(attemptLease time.Duration) error {
	if c.Interval <= 0 {
		return fmt.Errorf("REAPER_INTERVAL must be positive")
	}
	if c.MaxAttempts <= 0 {
		return fmt.Errorf("REAPER_MAX_ATTEMPTS must be positive")
	}
	if c.BatchSize <= 0 {
		return fmt.Errorf("REAPER_BATCH_SIZE must be positive")
	}
	if c.StreamMinIdle <= 0 {
		return fmt.Errorf("REAPER_STREAM_MIN_IDLE must be positive")
	}
	if c.StreamMinIdle <= attemptLease {
		return fmt.Errorf("REAPER_STREAM_MIN_IDLE must exceed JUDGE_ATTEMPT_LEASE")
	}
	return nil
}

func Load() (*Config, error) {
	_ = godotenv.Load()
	appEnv := envOr("APP_ENV", "development")
	switch appEnv {
	case "development", "test", "production":
	default:
		return nil, fmt.Errorf("APP_ENV must be development, test, or production")
	}

	matchDuration, err := time.ParseDuration(envOr("MATCH_DURATION", "10m"))
	if err != nil {
		return nil, fmt.Errorf("parse MATCH_DURATION: %w", err)
	}
	dispatchInterval, err := time.ParseDuration(envOr("SUBMISSION_DISPATCH_INTERVAL", "5s"))
	if err != nil || dispatchInterval <= 0 {
		return nil, fmt.Errorf("parse SUBMISSION_DISPATCH_INTERVAL: must be a positive duration")
	}
	reenqueueAfter, err := time.ParseDuration(envOr("SUBMISSION_REENQUEUE_AFTER", "30s"))
	if err != nil || reenqueueAfter <= 0 {
		return nil, fmt.Errorf("parse SUBMISSION_REENQUEUE_AFTER: must be a positive duration")
	}
	authTokenTTL, err := positiveDuration("AUTH_TOKEN_TTL", "24h")
	if err != nil {
		return nil, err
	}
	judge, err := loadJudgeConfig()
	if err != nil {
		return nil, err
	}
	reaper, err := loadReaperConfig(judge.AttemptLease)
	if err != nil {
		return nil, err
	}

	cfg := &Config{
		AppEnv: appEnv,
		Auth: AuthConfig{
			TokenTTL: authTokenTTL,
		},
		Postgres: PostgresConfig{
			DSN: envOr("POSTGRES_DSN", "postgres://codeduel:codeduel@localhost:5433/codeduel?sslmode=disable"),
		},
		Redis: RedisConfig{
			URL:  os.Getenv("REDIS_URL"),
			Addr: envOr("REDIS_ADDR", "localhost:6379"),
		},
		Match: MatchConfig{
			Duration:                   matchDuration,
			SubmissionDispatchInterval: dispatchInterval,
			SubmissionReenqueueAfter:   reenqueueAfter,
		},
		Log: LogConfig{
			Level:  strings.ToLower(envOr("LOG_LEVEL", "info")),
			Format: strings.ToLower(envOr("LOG_FORMAT", "text")),
		},
		Telemetry: TelemetryConfig{
			MetricsAddr:    os.Getenv("CODEDUEL_METRICS_ADDR"),
			TracesEndpoint: os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"),
			LogsEndpoint:   os.Getenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"),
		},
		Gateway: GatewayConfig{
			Addr:      envOr("GATEWAY_ADDR", ":8080"),
			JWTSecret: envOr("JWT_SECRET", "codeduel-dev-secret"),
		},
		Judge:  judge,
		Reaper: reaper,
	}

	return cfg, nil
}

func (c *Config) ValidateForRole(role string) error {
	if c == nil {
		return errors.New("missing config")
	}
	if role != "gateway" || c.AppEnv != "production" {
		return nil
	}
	secret := c.Gateway.JWTSecret
	if secret == "codeduel-dev-secret" || len(secret) < 32 || secret != strings.TrimSpace(secret) {
		return fmt.Errorf("JWT_SECRET must be an explicit, unpadded secret of at least 32 bytes for the production gateway")
	}
	return nil
}

func loadJudgeConfig() (JudgeConfig, error) {
	compileTimeout, err := positiveDuration("JUDGE_COMPILE_TIMEOUT", "10s")
	if err != nil {
		return JudgeConfig{}, err
	}
	testTimeout, err := positiveDuration("JUDGE_TEST_TIMEOUT", "5s")
	if err != nil {
		return JudgeConfig{}, err
	}
	totalTimeout, err := positiveDuration("JUDGE_TOTAL_TIMEOUT", "30s")
	if err != nil {
		return JudgeConfig{}, err
	}
	cleanupTimeout, err := positiveDuration("JUDGE_CLEANUP_TIMEOUT", "10s")
	if err != nil {
		return JudgeConfig{}, err
	}
	attemptLease, err := positiveDuration("JUDGE_ATTEMPT_LEASE", "1m")
	if err != nil {
		return JudgeConfig{}, err
	}

	cfg := JudgeConfig{
		CompileTimeout: compileTimeout,
		TestTimeout:    testTimeout,
		TotalTimeout:   totalTimeout,
		CleanupTimeout: cleanupTimeout,
		AttemptLease:   attemptLease,
		PythonImage:    envOr("JUDGE_PYTHON_IMAGE", "codeduel/sandbox-python:3.13"),
		CPPImage:       envOr("JUDGE_CPP_IMAGE", "codeduel/sandbox-cpp:gcc14"),
		JavaImage:      envOr("JUDGE_JAVA_IMAGE", "codeduel/sandbox-java:temurin21"),
		SandboxRuntime: envOr("JUDGE_SANDBOX_RUNTIME", ""),

		Executor:           strings.ToLower(envOr("JUDGE_EXECUTOR", JudgeExecutorDocker)),
		K8sNamespace:       envOr("JUDGE_K8S_NAMESPACE", ""),
		K8sRuntimeClass:    envOr("JUDGE_K8S_RUNTIME_CLASS", "gvisor"),
		K8sTolerationKey:   envOr("JUDGE_K8S_TOLERATION_KEY", "sandbox"),
		K8sTolerationValue: envOr("JUDGE_K8S_TOLERATION_VALUE", "true"),
	}
	nodeSelector, err := parseKeyValues("JUDGE_K8S_NODE_SELECTOR", "sandbox=true")
	if err != nil {
		return JudgeConfig{}, err
	}
	cfg.K8sNodeSelector = nodeSelector
	values := []struct {
		name     string
		fallback string
		target   *int64
	}{
		{"JUDGE_MAX_CODE_BYTES", "65536", &cfg.MaxCodeBytes},
		{"JUDGE_MAX_OUTPUT_BYTES", "1048576", &cfg.MaxOutputBytes},
		{"JUDGE_CPU_NANOS", "1000000000", &cfg.NanoCPUs},
		{"JUDGE_MEMORY_BYTES", "268435456", &cfg.MemoryBytes},
		{"JUDGE_MEMORY_SWAP_BYTES", "268435456", &cfg.MemorySwapBytes},
		{"JUDGE_PID_LIMIT", "64", &cfg.PIDLimit},
		{"JUDGE_WORKSPACE_BYTES", "67108864", &cfg.WorkspaceBytes},
		{"JUDGE_TMPFS_BYTES", "16777216", &cfg.TmpfsBytes},
	}
	for _, value := range values {
		parsed, parseErr := positiveInt64(value.name, value.fallback)
		if parseErr != nil {
			return JudgeConfig{}, parseErr
		}
		*value.target = parsed
	}
	concurrency, err := positiveInt64("JUDGE_CONCURRENCY", "2")
	if err != nil {
		return JudgeConfig{}, err
	}
	cfg.Concurrency = int(concurrency)
	if err := cfg.Validate(); err != nil {
		return JudgeConfig{}, fmt.Errorf("validate Judge config: %w", err)
	}
	return cfg, nil
}

func loadReaperConfig(attemptLease time.Duration) (ReaperConfig, error) {
	interval, err := positiveDuration("REAPER_INTERVAL", "10s")
	if err != nil {
		return ReaperConfig{}, err
	}
	streamMinIdle, err := positiveDuration("REAPER_STREAM_MIN_IDLE", "2m")
	if err != nil {
		return ReaperConfig{}, err
	}
	maxAttempts, err := positiveInt64("REAPER_MAX_ATTEMPTS", "3")
	if err != nil {
		return ReaperConfig{}, err
	}
	batchSize, err := positiveInt64("REAPER_BATCH_SIZE", "32")
	if err != nil {
		return ReaperConfig{}, err
	}
	cfg := ReaperConfig{
		Interval:      interval,
		MaxAttempts:   int(maxAttempts),
		StreamMinIdle: streamMinIdle,
		BatchSize:     int(batchSize),
	}
	if err := cfg.Validate(attemptLease); err != nil {
		return ReaperConfig{}, fmt.Errorf("validate Reaper config: %w", err)
	}
	return cfg, nil
}

func positiveDuration(name, fallback string) (time.Duration, error) {
	value, err := time.ParseDuration(envOr(name, fallback))
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("parse %s: must be a positive duration", name)
	}
	return value, nil
}

func positiveInt64(name, fallback string) (int64, error) {
	value, err := strconv.ParseInt(envOr(name, fallback), 10, 64)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("parse %s: must be a positive integer", name)
	}
	return value, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func parseKeyValues(name, fallback string) (map[string]string, error) {
	raw := envOr(name, fallback)
	if raw == "-" {
		return map[string]string{}, nil
	}
	result := make(map[string]string)
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		key, value, ok := strings.Cut(pair, "=")
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if !ok || key == "" {
			return nil, fmt.Errorf("parse %s: %q must be key=value", name, pair)
		}
		result[key] = value
	}
	return result, nil
}
