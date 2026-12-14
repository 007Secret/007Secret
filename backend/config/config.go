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

// DefaultTrustedProxies covers loopback and RFC1918 private networks (such as
// the local reverse proxy / Docker bridge network) without trusting arbitrary
// public X-Forwarded-For headers.
var DefaultTrustedProxies = []string{
	"127.0.0.1/32",
	"::1/128",
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
}

type Config struct {
	RedisAddr        string
	RedisPassword    string
	RedisDB          int
	ExpireTime       time.Duration
	Port             string
	TrustedProxies   []string
	CORSAllowOrigins []string
}

var AppConfig Config

// Init 读取配置。
//
// 有两种启动方式：
//   - 手动启动（go run . / 本地编译运行）：默认会加载当前目录的 .env（由 .env.example 复制而来），
//     文件不存在时直接使用环境变量与下面的默认值。
//   - 容器启动：镜像 Dockerfile 里设置了 LOAD_DOTENV=false，因此完全不读取 .env，
//     配置只来自镜像 ENV 与运行时环境变量。
//
// 可用 LOAD_DOTENV=false 显式关闭 .env 加载；无论哪种方式，未设置的项都使用默认值。
func Init() error {
	if getEnv("LOAD_DOTENV", "true") != "false" {
		if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	redisDB, err := getEnvInt("REDIS_DB", 0)
	if err != nil {
		return err
	}

	trustedProxies := getEnvList("TRUSTED_PROXIES", DefaultTrustedProxies)
	corsOrigins := getEnvList("CORS_ALLOW_ORIGINS", nil)

	AppConfig = Config{
		RedisAddr:        fmt.Sprintf("%s:%s", getEnv("REDIS_HOST", "localhost"), getEnv("REDIS_PORT", "6379")),
		RedisPassword:    getEnv("REDIS_PASSWORD", ""),
		RedisDB:          redisDB,
		ExpireTime:       24 * time.Hour,
		Port:             getEnv("PORT", "8080"),
		TrustedProxies:   trustedProxies,
		CORSAllowOrigins: corsOrigins,
	}

	return nil
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func getEnvList(key string, defaultValue []string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		if defaultValue == nil {
			return nil
		}
		out := make([]string, len(defaultValue))
		copy(out, defaultValue)
		return out
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// getEnvInt 解析整数环境变量；值非法时返回错误，而不是静默回退默认值
func getEnvInt(key string, defaultValue int) (int, error) {
	value := os.Getenv(key)
	if value == "" {
		return defaultValue, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("invalid %s=%q: %w", key, value, err)
	}
	return parsed, nil
}
