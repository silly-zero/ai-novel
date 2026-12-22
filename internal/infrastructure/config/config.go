package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/viper"
)

type Config struct {
	App      AppConfig      `mapstructure:"app"`
	Database DatabaseConfig `mapstructure:"database"`
	LLM      LLMConfig      `mapstructure:"llm"`
	RAG      RAGConfig      `mapstructure:"-"`
}

type AppConfig struct {
	Env                      string        `mapstructure:"env"`
	ListenAddr               string        `mapstructure:"listen_addr"`
	CorsOrigins              []string      `mapstructure:"-"`
	MaxConcurrentGenerations int           `mapstructure:"-"`
	ReadHeaderTimeout        time.Duration `mapstructure:"-"`
	ReadTimeout              time.Duration `mapstructure:"-"`
	WriteTimeout             time.Duration `mapstructure:"-"`
	IdleTimeout              time.Duration `mapstructure:"-"`
	GenerationTimeout        time.Duration `mapstructure:"-"`
	DerivedTimeout           time.Duration `mapstructure:"-"`
	StartupTimeout           time.Duration `mapstructure:"-"`
	ShutdownTimeout          time.Duration `mapstructure:"-"`
}

type DatabaseConfig struct {
	Postgres PostgresConfig `mapstructure:"postgres"`
}

type PostgresConfig struct {
	Host              string `mapstructure:"host"`
	Port              int    `mapstructure:"port"`
	User              string `mapstructure:"user"`
	Password          string `mapstructure:"password"`
	DBName            string `mapstructure:"dbname"`
	SSLMode           string `mapstructure:"sslmode"`
	EnableForeignKeys bool   `mapstructure:"enable_foreign_keys"`
}

type LLMConfig struct {
	Chat      ChatConfig      `mapstructure:"chat"`
	Reviewer  ReviewerConfig  `mapstructure:"reviewer"`
	Embedding EmbeddingConfig `mapstructure:"embedding"`
	Derived   ChatConfig      `mapstructure:"derived"`
}

type ReviewerConfig struct {
	Model       string   `mapstructure:"model"`
	Temperature *float32 `mapstructure:"-"`
}

type ChatConfig struct {
	APIKey          string        `mapstructure:"api_key"`
	BaseURL         string        `mapstructure:"base_url"`
	Model           string        `mapstructure:"model"`
	MaxTokens       int           `mapstructure:"max_tokens"`
	ReasoningEffort string        `mapstructure:"reasoning_effort"`
	Timeout         time.Duration `mapstructure:"-"`
}

type EmbeddingConfig struct {
	APIKey  string `mapstructure:"api_key"`
	BaseURL string `mapstructure:"base_url"`
	Model   string `mapstructure:"model"`
	// BatchSize 是单次 embedding 请求的最大文本条数；部分服务有硬上限（如 DashScope 为 10），
	// 默认 10，可通过 llm.embedding.batch_size 或 LLM_EMBEDDING_BATCH_SIZE 调整。
	BatchSize int           `mapstructure:"batch_size"`
	Timeout   time.Duration `mapstructure:"-"`
}

type RAGConfig struct {
	MinSimilarity        float32
	CandidateLimit       int
	RecentCandidateLimit int
	ResultLimit          int
	MaxQueries           int
	MaxContextMemories   int
}

func LoadConfig(configPath string) (*Config, error) {
	v := viper.New()
	v.SetConfigName("config")
	v.SetConfigType("yaml")
	v.AddConfigPath(configPath)
	v.AddConfigPath(".")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AllowEmptyEnv(true)
	v.AutomaticEnv()
	for key, value := range map[string]any{
		"database.postgres.host":                "localhost",
		"database.postgres.port":                5432,
		"database.postgres.user":                "postgres",
		"database.postgres.dbname":              "ai_novel",
		"database.postgres.sslmode":             "disable",
		"database.postgres.enable_foreign_keys": false,
		"app.listen_addr":                       "127.0.0.1:8081",
		"app.cors_origins":                      "http://localhost:5173,http://127.0.0.1:5173",
		"app.max_concurrent_generations":        2,
		"app.read_header_timeout":               "5s",
		"app.read_timeout":                      "15s",
		"app.write_timeout":                     "30s",
		"app.idle_timeout":                      "60s",
		"app.generation_timeout":                "30m",
		"app.derived_timeout":                   "15m",
		"app.startup_timeout":                   "15s",
		"app.shutdown_timeout":                  "15s",
		"llm.embedding.batch_size":              10,
		"rag.min_similarity":                    "0.55",
		"rag.candidate_limit":                   100,
		"rag.recent_candidate_limit":            50,
		"rag.result_limit":                      4,
		"rag.max_queries":                       4,
		"rag.max_context_memories":              8,
	} {
		v.SetDefault(key, value)
	}

	for key, env := range map[string]string{
		"app.listen_addr":                "APP_LISTEN_ADDR",
		"app.cors_origins":               "APP_CORS_ORIGINS",
		"app.max_concurrent_generations": "APP_MAX_CONCURRENT_GENERATIONS",
		"app.read_header_timeout":        "APP_READ_HEADER_TIMEOUT",
		"app.read_timeout":               "APP_READ_TIMEOUT",
		"app.write_timeout":              "APP_WRITE_TIMEOUT",
		"app.idle_timeout":               "APP_IDLE_TIMEOUT",
		"app.generation_timeout":         "APP_GENERATION_TIMEOUT",
		"app.derived_timeout":            "APP_DERIVED_TIMEOUT",
		"app.startup_timeout":            "APP_STARTUP_TIMEOUT",
		"app.shutdown_timeout":           "APP_SHUTDOWN_TIMEOUT",
		"rag.min_similarity":             "RAG_MIN_SIMILARITY",
		"rag.candidate_limit":            "RAG_CANDIDATE_LIMIT",
		"rag.recent_candidate_limit":     "RAG_RECENT_CANDIDATE_LIMIT",
		"rag.result_limit":               "RAG_RESULT_LIMIT",
		"rag.max_queries":                "RAG_MAX_QUERIES",
		"rag.max_context_memories":       "RAG_MAX_CONTEXT_MEMORIES",
	} {
		if err := v.BindEnv(key, env); err != nil {
			return nil, fmt.Errorf("bind %s: %w", key, err)
		}
	}

	for key, env := range map[string]string{
		"database.postgres.host":                "DATABASE_POSTGRES_HOST",
		"database.postgres.port":                "DATABASE_POSTGRES_PORT",
		"database.postgres.user":                "DATABASE_POSTGRES_USER",
		"database.postgres.password":            "DATABASE_POSTGRES_PASSWORD",
		"database.postgres.dbname":              "DATABASE_POSTGRES_DBNAME",
		"database.postgres.sslmode":             "DATABASE_POSTGRES_SSLMODE",
		"database.postgres.enable_foreign_keys": "DATABASE_POSTGRES_ENABLE_FOREIGN_KEYS",
	} {
		if err := v.BindEnv(key, env); err != nil {
			return nil, fmt.Errorf("bind %s: %w", key, err)
		}
	}

	for key, env := range map[string]string{
		"llm.chat.api_key":         "LLM_CHAT_API_KEY",
		"llm.chat.base_url":        "LLM_CHAT_BASE_URL",
		"llm.chat.model":           "LLM_CHAT_MODEL",
		"llm.chat.max_tokens":      "LLM_CHAT_MAX_TOKENS",
		"llm.chat.timeout":         "LLM_CHAT_TIMEOUT",
		"llm.reviewer.model":       "LLM_REVIEWER_MODEL",
		"llm.reviewer.temperature": "LLM_REVIEWER_TEMPERATURE",
		"llm.derived.api_key":      "LLM_DERIVED_API_KEY",
		"llm.derived.base_url":     "LLM_DERIVED_BASE_URL",
		"llm.derived.model":        "LLM_DERIVED_MODEL",
		"llm.derived.max_tokens":   "LLM_DERIVED_MAX_TOKENS",
		"llm.embedding.api_key":    "LLM_EMBEDDING_API_KEY",
		"llm.embedding.base_url":   "LLM_EMBEDDING_BASE_URL",
		"llm.embedding.model":      "LLM_EMBEDDING_MODEL",
		"llm.embedding.batch_size": "LLM_EMBEDDING_BATCH_SIZE",
		"llm.embedding.timeout":    "LLM_EMBEDDING_TIMEOUT",
	} {
		if err := v.BindEnv(key, env); err != nil {
			return nil, fmt.Errorf("bind %s: %w", key, err)
		}
	}

	if err := v.ReadInConfig(); err != nil {
		var notFound viper.ConfigFileNotFoundError
		if !errors.As(err, &notFound) {
			return nil, fmt.Errorf("failed to read config file: %w", err)
		}
	}

	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}

	postgresPort, err := parsePositiveInt(v, "database.postgres.port")
	if err != nil {
		return nil, err
	}
	if postgresPort > 65535 {
		return nil, fmt.Errorf("database.postgres.port must be less than or equal to 65535")
	}
	postgresForeignKeys, err := parseBool(v, "database.postgres.enable_foreign_keys")
	if err != nil {
		return nil, err
	}
	maxTokens, err := parsePositiveInt(v, "llm.chat.max_tokens")
	if err != nil {
		return nil, err
	}
	chatTimeout, err := parseDuration(v, "llm.chat.timeout")
	if err != nil {
		return nil, err
	}
	embeddingTimeout, err := parseDuration(v, "llm.embedding.timeout")
	if err != nil {
		return nil, err
	}
	embeddingBatchSize, err := parsePositiveInt(v, "llm.embedding.batch_size")
	if err != nil {
		return nil, err
	}
	reviewerTemperature, err := parseOptionalFloat(v, "llm.reviewer.temperature", 0, 2)
	if err != nil {
		return nil, err
	}
	maxConcurrent, err := parsePositiveInt(v, "app.max_concurrent_generations")
	if err != nil {
		return nil, err
	}
	appDurations := make(map[string]time.Duration)
	for _, key := range []string{
		"app.read_header_timeout",
		"app.read_timeout",
		"app.write_timeout",
		"app.idle_timeout",
		"app.generation_timeout",
		"app.derived_timeout",
		"app.startup_timeout",
		"app.shutdown_timeout",
	} {
		duration, durationErr := parseDuration(v, key)
		if durationErr != nil {
			return nil, durationErr
		}
		appDurations[key] = duration
	}
	origins, err := parseCorsOrigins(v.GetString("app.cors_origins"))
	if err != nil {
		return nil, err
	}
	ragMinSimilarity, err := parseUnitFloat(v, "rag.min_similarity")
	if err != nil {
		return nil, err
	}
	ragLimits := make(map[string]int)
	for _, key := range []string{
		"rag.candidate_limit",
		"rag.recent_candidate_limit",
		"rag.result_limit",
		"rag.max_queries",
		"rag.max_context_memories",
	} {
		limit, limitErr := parsePositiveInt(v, key)
		if limitErr != nil {
			return nil, limitErr
		}
		ragLimits[key] = limit
	}

	cfg.Database.Postgres.Port = postgresPort
	cfg.Database.Postgres.EnableForeignKeys = postgresForeignKeys
	cfg.App.CorsOrigins = origins
	cfg.App.MaxConcurrentGenerations = maxConcurrent
	cfg.App.ReadHeaderTimeout = appDurations["app.read_header_timeout"]
	cfg.App.ReadTimeout = appDurations["app.read_timeout"]
	cfg.App.WriteTimeout = appDurations["app.write_timeout"]
	cfg.App.IdleTimeout = appDurations["app.idle_timeout"]
	cfg.App.GenerationTimeout = appDurations["app.generation_timeout"]
	cfg.App.DerivedTimeout = appDurations["app.derived_timeout"]
	cfg.App.StartupTimeout = appDurations["app.startup_timeout"]
	cfg.App.ShutdownTimeout = appDurations["app.shutdown_timeout"]
	cfg.LLM.Chat.MaxTokens = maxTokens
	cfg.LLM.Chat.Timeout = chatTimeout
	cfg.LLM.Derived.Timeout = chatTimeout
	cfg.LLM.Reviewer.Temperature = reviewerTemperature
	cfg.LLM.Embedding.Timeout = embeddingTimeout
	cfg.LLM.Embedding.BatchSize = embeddingBatchSize
	cfg.RAG.MinSimilarity = ragMinSimilarity
	cfg.RAG.CandidateLimit = ragLimits["rag.candidate_limit"]
	cfg.RAG.RecentCandidateLimit = ragLimits["rag.recent_candidate_limit"]
	cfg.RAG.ResultLimit = ragLimits["rag.result_limit"]
	cfg.RAG.MaxQueries = ragLimits["rag.max_queries"]
	cfg.RAG.MaxContextMemories = ragLimits["rag.max_context_memories"]

	if err := validate(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func parseOptionalFloat(v *viper.Viper, key string, min, max float32) (*float32, error) {
	if !v.IsSet(key) {
		return nil, nil
	}
	raw := strings.TrimSpace(v.GetString(key))
	if raw == "" {
		return nil, fmt.Errorf("%s must be a number", key)
	}
	parsed, err := strconv.ParseFloat(raw, 32)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return nil, fmt.Errorf("%s must be a finite number", key)
	}
	value := float32(parsed)
	if value < min || value > max {
		return nil, fmt.Errorf("%s must be between %g and %g", key, min, max)
	}
	return &value, nil
}

func parseUnitFloat(v *viper.Viper, key string) (float32, error) {
	value := v.Get(key)
	var parsed float64
	var err error

	switch value := value.(type) {
	case string:
		raw := strings.TrimSpace(value)
		if raw == "" {
			return 0, fmt.Errorf("%s is required", key)
		}
		parsed, err = strconv.ParseFloat(raw, 32)
	case float32:
		parsed = float64(value)
	case float64:
		parsed = value
	case int:
		parsed = float64(value)
	case int8:
		parsed = float64(value)
	case int16:
		parsed = float64(value)
	case int32:
		parsed = float64(value)
	case int64:
		parsed = float64(value)
	case uint:
		parsed = float64(value)
	case uint8:
		parsed = float64(value)
	case uint16:
		parsed = float64(value)
	case uint32:
		parsed = float64(value)
	case uint64:
		parsed = float64(value)
	case nil:
		return 0, fmt.Errorf("%s is required", key)
	default:
		return 0, fmt.Errorf("%s must be a number", key)
	}
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return 0, fmt.Errorf("%s must be a finite number", key)
	}
	if parsed < 0 || parsed > 1 {
		return 0, fmt.Errorf("%s must be between zero and one", key)
	}
	return float32(parsed), nil
}

func parsePositiveInt(v *viper.Viper, key string) (int, error) {
	value := v.Get(key)
	var parsed int64

	switch value := value.(type) {
	case string:
		raw := strings.TrimSpace(value)
		if raw == "" {
			return 0, fmt.Errorf("%s is required", key)
		}
		var err error
		parsed, err = strconv.ParseInt(raw, 10, 0)
		if err != nil {
			return 0, fmt.Errorf("%s must be an integer", key)
		}
	case int:
		parsed = int64(value)
	case int8:
		parsed = int64(value)
	case int16:
		parsed = int64(value)
	case int32:
		parsed = int64(value)
	case int64:
		parsed = value
	case uint:
		if uint64(value) > uint64(^uint(0)>>1) {
			return 0, fmt.Errorf("%s must be an integer", key)
		}
		parsed = int64(value)
	case uint8:
		parsed = int64(value)
	case uint16:
		parsed = int64(value)
	case uint32:
		parsed = int64(value)
	case uint64:
		if value > uint64(^uint(0)>>1) {
			return 0, fmt.Errorf("%s must be an integer", key)
		}
		parsed = int64(value)
	case nil:
		return 0, fmt.Errorf("%s is required", key)
	default:
		return 0, fmt.Errorf("%s must be an integer", key)
	}

	if parsed <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero", key)
	}
	return int(parsed), nil
}

func parseBool(v *viper.Viper, key string) (bool, error) {
	raw := strings.TrimSpace(v.GetString(key))
	if raw == "" {
		return false, fmt.Errorf("%s is required", key)
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean", key)
	}
	return parsed, nil
}
func parseCorsOrigins(raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	origins := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		origin := strings.TrimSpace(part)
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" ||
			parsed.Host == "" || parsed.User != nil || parsed.Path != "" ||
			parsed.RawQuery != "" || parsed.Fragment != "" ||
			!isLoopbackHost(parsed.Hostname()) {
			return nil, errors.New("app.cors_origins must contain local HTTP origins without paths")
		}
		if port := parsed.Port(); port != "" {
			parsedPort, portErr := strconv.Atoi(port)
			if portErr != nil || parsedPort < 1 || parsedPort > 65535 {
				return nil, errors.New("app.cors_origins must contain local HTTP origins with valid ports")
			}
		}
		if _, ok := seen[origin]; ok {
			continue
		}
		seen[origin] = struct{}{}
		origins = append(origins, origin)
	}
	if len(origins) == 0 {
		return nil, errors.New("app.cors_origins is required")
	}
	return origins, nil
}

func validateListenAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || !isLoopbackHost(host) {
		return errors.New("app.listen_addr must use a loopback host and explicit port")
	}
	parsedPort, err := strconv.Atoi(port)
	if err != nil || parsedPort < 1 || parsedPort > 65535 {
		return errors.New("app.listen_addr must use a loopback host and valid port")
	}
	return nil
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(strings.TrimSuffix(host, "."))
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func parseDuration(v *viper.Viper, key string) (time.Duration, error) {
	raw := strings.TrimSpace(v.GetString(key))
	if raw == "" {
		return 0, fmt.Errorf("%s is required", key)
	}
	duration, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be a duration with a unit: %w", key, err)
	}
	if duration <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero", key)
	}
	return duration, nil
}

func validate(cfg *Config) error {
	cfg.Database.Postgres.Host = strings.TrimSpace(cfg.Database.Postgres.Host)
	cfg.Database.Postgres.User = strings.TrimSpace(cfg.Database.Postgres.User)
	cfg.Database.Postgres.DBName = strings.TrimSpace(cfg.Database.Postgres.DBName)
	cfg.Database.Postgres.SSLMode = strings.TrimSpace(strings.ToLower(cfg.Database.Postgres.SSLMode))
	for _, field := range []struct {
		path  string
		value string
	}{
		{path: "database.postgres.host", value: cfg.Database.Postgres.Host},
		{path: "database.postgres.user", value: cfg.Database.Postgres.User},
		{path: "database.postgres.dbname", value: cfg.Database.Postgres.DBName},
	} {
		if field.value == "" {
			return fmt.Errorf("%s is required", field.path)
		}
	}
	validSSLMode := map[string]bool{"disable": true, "allow": true, "prefer": true, "require": true, "verify-ca": true, "verify-full": true}
	if !validSSLMode[cfg.Database.Postgres.SSLMode] {
		return fmt.Errorf("database.postgres.sslmode is invalid")
	}
	cfg.App.ListenAddr = strings.TrimSpace(cfg.App.ListenAddr)
	if err := validateListenAddr(cfg.App.ListenAddr); err != nil {
		return err
	}
	cfg.LLM.Chat.APIKey = strings.TrimSpace(cfg.LLM.Chat.APIKey)
	cfg.LLM.Chat.BaseURL = strings.TrimSpace(cfg.LLM.Chat.BaseURL)
	cfg.LLM.Chat.Model = strings.TrimSpace(cfg.LLM.Chat.Model)
	cfg.LLM.Chat.ReasoningEffort = strings.ToLower(strings.TrimSpace(cfg.LLM.Chat.ReasoningEffort))
	cfg.LLM.Reviewer.Model = strings.TrimSpace(cfg.LLM.Reviewer.Model)
	cfg.LLM.Derived = normalizeDerivedChatConfig(cfg.LLM.Derived, cfg.LLM.Chat)
	cfg.LLM.Embedding.APIKey = strings.TrimSpace(cfg.LLM.Embedding.APIKey)
	cfg.LLM.Embedding.BaseURL = strings.TrimSpace(cfg.LLM.Embedding.BaseURL)
	cfg.LLM.Embedding.Model = strings.TrimSpace(cfg.LLM.Embedding.Model)

	for _, field := range []struct {
		path  string
		value string
	}{
		{path: "llm.chat.api_key", value: cfg.LLM.Chat.APIKey},
		{path: "llm.chat.base_url", value: cfg.LLM.Chat.BaseURL},
		{path: "llm.chat.model", value: cfg.LLM.Chat.Model},
		{path: "llm.embedding.api_key", value: cfg.LLM.Embedding.APIKey},
		{path: "llm.embedding.base_url", value: cfg.LLM.Embedding.BaseURL},
		{path: "llm.embedding.model", value: cfg.LLM.Embedding.Model},
	} {
		if field.value == "" {
			return fmt.Errorf("%s is required", field.path)
		}
	}
	if isPlaceholderAPIKey(cfg.LLM.Chat.APIKey) {
		return fmt.Errorf("llm.chat.api_key is not configured")
	}
	if isPlaceholderAPIKey(cfg.LLM.Embedding.APIKey) {
		return fmt.Errorf("llm.embedding.api_key is not configured")
	}
	if cfg.LLM.Chat.MaxTokens <= 0 {
		return fmt.Errorf("llm.chat.max_tokens must be greater than zero")
	}
	switch cfg.LLM.Chat.ReasoningEffort {
	case "", "low", "medium", "high":
	default:
		return fmt.Errorf("llm.chat.reasoning_effort must be one of low, medium, high")
	}
	switch cfg.LLM.Derived.ReasoningEffort {
	case "", "low", "medium", "high":
	default:
		return fmt.Errorf("llm.derived.reasoning_effort must be one of low, medium, high")
	}
	if cfg.LLM.Derived.MaxTokens <= 0 {
		return fmt.Errorf("llm.derived.max_tokens must be greater than zero")
	}
	if cfg.RAG.CandidateLimit < cfg.RAG.ResultLimit {
		return fmt.Errorf("rag.candidate_limit must be greater than or equal to rag.result_limit")
	}
	return nil
}

// normalizeDerivedChatConfig 将派生（记忆/角色/世界观）模型配置规范化：
// 任一字段留空则回落到 chat 配置，使派生默认走正文模型，但可用独立 key/base_url/model 隔离。
func normalizeDerivedChatConfig(derived, chat ChatConfig) ChatConfig {
	derived.APIKey = strings.TrimSpace(derived.APIKey)
	derived.BaseURL = strings.TrimSpace(derived.BaseURL)
	derived.Model = strings.TrimSpace(derived.Model)
	derived.ReasoningEffort = strings.ToLower(strings.TrimSpace(derived.ReasoningEffort))
	if derived.APIKey == "" {
		derived.APIKey = chat.APIKey
	}
	if derived.BaseURL == "" {
		derived.BaseURL = chat.BaseURL
	}
	if derived.Model == "" {
		derived.Model = chat.Model
	}
	if derived.MaxTokens <= 0 {
		derived.MaxTokens = chat.MaxTokens
	}
	if derived.ReasoningEffort == "" {
		derived.ReasoningEffort = chat.ReasoningEffort
	}
	return derived
}

func isPlaceholderAPIKey(value string) bool {
	switch strings.ToLower(value) {
	case "你的key", "your-api-key":
		return true
	default:
		return false
	}
}
