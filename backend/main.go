package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/007Secret/007Secret/api"
	"github.com/007Secret/007Secret/config"
	"github.com/007Secret/007Secret/utils"
	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
)

func main() {
	// 先初始化配置（在本地开发模式下会通过 godotenv 加载 backend/.env）
	if err := config.Init(); err != nil {
		log.Fatal("Failed to load config:", err)
	}

	// 显式按 GIN_MODE 设置运行模式（release=关闭调试日志，未设置则 debug）。
	// gin 只在包 init 时读一次该变量；在 config.Init 加载 .env 后重新应用才会生效。
	if mode := os.Getenv(gin.EnvGinMode); mode != "" {
		gin.SetMode(mode)
	}

	// 初始化Redis连接
	if err := utils.InitRedis(); err != nil {
		log.Fatal("Failed to connect to Redis:", err)
	}

	// 启动带连接头与空闲超时保护的 HTTP 服务器（不设全局 WriteTimeout 以免切断长生命周期 WebSocket）
	addr := ":" + config.AppConfig.Port
	server := &http.Server{
		Addr:              addr,
		Handler:           setupRouter(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	fmt.Printf("Server is running on http://localhost%s\n", addr)
	log.Fatal(server.ListenAndServe())
}

// setupRouter 构建 Gin 路由。单独拆出以便测试直接校验路由表。
func setupRouter() *gin.Engine {
	r := gin.New()
	r.Use(
		gin.LoggerWithFormatter(func(param gin.LogFormatterParams) string {
			path := param.Path
			if param.Request != nil && param.Request.URL != nil {
				// 仅记录路由路径，剥离 ?key=... 查询字符串，避免分享标识落入访问日志
				path = param.Request.URL.Path
			}
			return fmt.Sprintf("[GIN] %s | %3d | %13v | %15s | %-7s %q\n",
				param.TimeStamp.Format("2006/01/02 - 15:04:05"),
				param.StatusCode,
				param.Latency,
				param.ClientIP,
				param.Method,
				path,
			)
		}),
		gin.Recovery(),
	)

	// 仅信任回环与内网反代（避免攻击者伪造 X-Forwarded-For 绕过按 IP 限流）
	trustedProxies := config.AppConfig.TrustedProxies
	if len(trustedProxies) == 0 {
		trustedProxies = config.DefaultTrustedProxies
	}
	if err := r.SetTrustedProxies(trustedProxies); err != nil {
		log.Printf("Warning: failed to set trusted proxies: %v", err)
	}

	// 安全响应头（API 直接访问时也生效；SPA 文档的头由 nginx 设置）
	r.Use(api.NewSecurityHeaders())

	// 前端与后端默认同源（通过 Nginx / Vite 代理），仅在显式配置 CORS_ALLOW_ORIGINS 时启用 CORS，
	// 避免 AllowOrigins="*" 与 AllowCredentials=true 的不安全组合。
	if len(config.AppConfig.CORSAllowOrigins) > 0 {
		r.Use(cors.New(cors.Config{
			AllowOrigins:     config.AppConfig.CORSAllowOrigins,
			AllowMethods:     []string{"GET", "POST", "OPTIONS"},
			AllowHeaders:     []string{"Content-Type"},
			AllowCredentials: false,
		}))
	}

	// 注册路由处理器（统一先执行限流 Guard，再执行请求体上限）
	signalingHub := api.NewSignalingHub()
	r.POST("/api/secret", api.NewSecretCreateGuard(), api.NewBodyLimit(api.MaxRequestBodyBytes), api.CreateSecretHandler)
	r.POST("/api/secret/get", api.NewSecretGetGuard(), api.NewBodyLimit(api.MaxRequestBodyBytes), api.GetSecretHandler)
	r.GET("/api/transfer/signal", api.NewSignalGuard(), signalingHub.Handle)

	return r
}
