// Package main 提供 Aster Gateway 服务进程的启动、组装和优雅关闭入口。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/app"
	"aster-gateway/internal/config"
	"aster-gateway/internal/credential"
	"aster-gateway/internal/identity"
	"aster-gateway/internal/logging"
	"aster-gateway/internal/provider"
	"aster-gateway/internal/storage/sqlstore"
	openaiupstream "aster-gateway/internal/upstream/openai"
)

// main 加载配置和日志器，建立信号上下文并运行服务。
func main() {
	// 1. 在创建业务依赖前读取并校验全部环境配置。
	cfg, err := config.FromEnv()
	if err != nil {
		slog.Error("configuration rejected", "error", err)
		os.Exit(1)
	}

	// 2. 使用配置级别创建统一 JSON 日志器。
	logger, err := logging.New(os.Stdout, cfg.Logging.Level)
	if err != nil {
		slog.Error("logger configuration rejected", "error", err)
		os.Exit(1)
	}

	// 3. 把中断和终止信号转换为可向下传播的取消上下文。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// 4. 运行服务；任何启动或运行错误都会记录并以非零状态退出。
	if err := run(ctx, cfg, logger); err != nil {
		logger.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

// run 按依赖顺序组装数据库、身份、令牌、渠道和 HTTP 服务，并执行优雅关闭。
func run(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	// 1. 创建数据库连接池并验证连通性。
	store, err := sqlstore.Open(ctx, sqlstore.Options{
		Driver:       cfg.Database.Driver,
		DSN:          cfg.Database.DSN,
		MaxOpenConns: cfg.Database.MaxOpenConns,
		MaxIdleConns: cfg.Database.MaxIdleConns,
	})
	if err != nil {
		return fmt.Errorf("initialize persistence: %w", err)
	}
	// 连接池在 HTTP 服务完全停止后关闭，关闭失败只记录日志。
	defer func() {
		if err := store.Close(); err != nil {
			logger.Error("database close failed", "error", err)
		}
	}()
	logger.Info("database connected", "driver", cfg.Database.Driver)

	// 2. 在监听端口前完成全部数据库迁移。
	if err := store.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate persistence: %w", err)
	}
	logger.Info("database migrations complete")

	// 3. 创建密码和后台 JWT 安全组件。
	passwords, err := identity.NewPasswords(cfg.Auth.BcryptCost)
	if err != nil {
		return fmt.Errorf("initialize password security: %w", err)
	}
	// tokens 使用配置的签发者、密钥和有效期。
	tokens, err := identity.NewTokens(identity.TokenOptions{
		Secret: []byte(cfg.Auth.JWTSecret),
		Issuer: cfg.Auth.Issuer,
		TTL:    cfg.Auth.AccessTokenTTL,
	})
	if err != nil {
		return fmt.Errorf("initialize token security: %w", err)
	}
	// 4. 注入仓储、密码和 JWT 组件，创建身份服务。
	identityService, err := identity.NewService(store, passwords, tokens)
	if err != nil {
		return fmt.Errorf("initialize identity service: %w", err)
	}
	// 5. 只有成对配置了引导凭据时才尝试幂等创建首位管理员。
	if cfg.Auth.BootstrapAdminEmail != "" {
		admin, created, err := identityService.BootstrapAdmin(
			ctx,
			cfg.Auth.BootstrapAdminEmail,
			cfg.Auth.BootstrapAdminPassword,
		)
		if err != nil {
			return fmt.Errorf("bootstrap administrator: %w", err)
		}
		if created {
			// 日志只包含公开用户信息，不包含密码或哈希。
			logger.Info("administrator bootstrapped", "user_id", admin.ID, "email", admin.Email)
		}
	}
	// 6. 创建供后续模型接口验证下游调用者的 API 令牌服务。
	apiTokenService, err := apitoken.NewService(store, apitoken.Options{})
	if err != nil {
		return fmt.Errorf("initialize API token service: %w", err)
	}
	// 7. 创建上游凭据加密器和服务商渠道领域服务。
	credentialCipher, err := credential.New(cfg.Security.ProviderCredentialKey, nil)
	if err != nil {
		return fmt.Errorf("initialize provider credential security: %w", err)
	}
	providerChannelService, err := provider.NewService(store, credentialCipher)
	if err != nil {
		return fmt.Errorf("initialize provider channel service: %w", err)
	}
	// 8. 为短请求和长流分别创建拒绝重定向的 OpenAI 官方客户端。
	openAIClient, err := openaiupstream.NewClientWithOptions(openaiupstream.ClientOptions{
		HTTPClient: openaiupstream.NewHTTPClient(cfg.Upstream.RequestTimeout),
		StreamHTTPClient: openaiupstream.NewStreamingHTTPClient(
			cfg.Upstream.RequestTimeout,
		),
		UserAgent:         "aster-gateway/" + cfg.App.Version,
		StreamOpenTimeout: cfg.Upstream.RequestTimeout,
		StreamIdleTimeout: cfg.Upstream.StreamIdleTimeout,
		StreamMaxDuration: cfg.Upstream.StreamMaxDuration,
	})
	if err != nil {
		return fmt.Errorf("initialize OpenAI upstream client: %w", err)
	}

	// 9. 组装 HTTP 路由依赖，再通过统一构造器应用服务器生命周期超时。
	handler := app.NewHandler(app.Dependencies{
		Info:             app.Info{Service: cfg.App.Name, Version: cfg.App.Version},
		Logger:           logger,
		Readiness:        store,
		Identity:         identityService,
		APITokens:        apiTokenService,
		ProviderChannels: providerChannelService,
		OpenAI:           openAIClient,
		WriteTimeout:     cfg.HTTP.WriteTimeout,
	})
	server := newHTTPServer(cfg.HTTP, handler)

	// serveErr 缓冲监听协程的唯一终止结果，避免关闭流程阻塞协程。
	serveErr := make(chan error, 1)
	// 10. 在独立协程中启动阻塞的 HTTP 监听。
	go func() {
		logger.Info("http server listening", "address", cfg.HTTP.Addr, "environment", cfg.App.Env, "version", cfg.App.Version)
		serveErr <- server.ListenAndServe()
	}()

	// 11. 等待监听失败、服务器关闭或操作系统终止信号。
	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve HTTP: %w", err)
	case <-ctx.Done():
		logger.Info("shutdown requested")
	}

	// 12. 优先优雅关闭；超时后强制断开连接并等待监听协程退出。
	if err := shutdownHTTPServer(server, serveErr, cfg.HTTP.ShutdownTimeout); err != nil {
		return err
	}
	return nil
}

// newHTTPServer 创建具有读取、写入和连接生命周期边界的生产 HTTP 服务器。
func newHTTPServer(httpConfig config.HTTP, handler http.Handler) *http.Server {
	// 聊天路由会在进入处理器时清除绝对写时限，再为每次实际写入单独设置期限。
	server := &http.Server{
		Addr:              httpConfig.Addr,
		Handler:           handler,
		ReadHeaderTimeout: httpConfig.ReadHeaderTimeout,
		ReadTimeout:       httpConfig.ReadTimeout,
		WriteTimeout:      httpConfig.WriteTimeout,
		IdleTimeout:       httpConfig.IdleTimeout,
	}
	return server
}

// shutdownHTTPServer 在给定时限内优雅停止 HTTP 服务，超时后强制关闭并回收监听协程。
func shutdownHTTPServer(server *http.Server, serveErr <-chan error, timeout time.Duration) error {
	// 1. 停止接受新连接，并在独立超时上下文中等待活跃请求完成。
	shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	shutdownErr := server.Shutdown(shutdownCtx)

	// 2. 优雅关闭超时时强制断开仍然活跃的连接，避免数据库先于 HTTP 停止。
	var result error
	if shutdownErr != nil {
		result = fmt.Errorf("shutdown HTTP server: %w", shutdownErr)
		if closeErr := server.Close(); closeErr != nil {
			result = errors.Join(result, fmt.Errorf("force close HTTP server: %w", closeErr))
		}
	}

	// 3. 无论关闭路径是否成功，都等待监听协程返回后再允许上层释放数据库。
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		result = errors.Join(result, fmt.Errorf("serve HTTP during shutdown: %w", err))
	}
	return result
}
