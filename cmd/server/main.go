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

	"aster-gateway/internal/abuse"
	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/app"
	"aster-gateway/internal/audit"
	"aster-gateway/internal/config"
	"aster-gateway/internal/credential"
	"aster-gateway/internal/identity"
	"aster-gateway/internal/logging"
	"aster-gateway/internal/observability"
	"aster-gateway/internal/provider"
	"aster-gateway/internal/routing"
	"aster-gateway/internal/storage/sqlstore"
	anthropicupstream "aster-gateway/internal/upstream/anthropic"
	geminiupstream "aster-gateway/internal/upstream/gemini"
	openaiupstream "aster-gateway/internal/upstream/openai"
	"aster-gateway/internal/usage"
)

// maxHTTPHeaderBytes 限制单个入站请求头总大小，降低超大头部占用连接与内存的风险。
const maxHTTPHeaderBytes = 64 << 10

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

// modelRoutingDependencies 保存公共模型路由和管理模型发现共用的启动依赖。
type modelRoutingDependencies struct {
	// OpenAI 为管理接口提供 OpenAI 官方模型发现客户端。
	OpenAI *openaiupstream.Client
	// Router 为公共聊天与 Responses 接口提供多渠道编排能力。
	Router *routing.Service
}

// newModelRoutingDependencies 构造三种协议客户端、适配器、选择器、熔断器和路由服务。
func newModelRoutingDependencies(
	cfg config.Config,
	channels routing.ChannelResolver,
	metrics *observability.Metrics,
) (modelRoutingDependencies, error) {
	// 1. 每个协议使用固定公开 User-Agent，且不包含渠道名称或凭据。
	userAgent := "aster-gateway/" + cfg.App.Version

	// 2. OpenAI 客户端分别持有普通和流式传输，并继续服务管理模型发现。
	openAIClient, err := openaiupstream.NewClientWithOptions(
		openaiupstream.ClientOptions{
			HTTPClient: observability.WrapHTTPClient(
				openaiupstream.NewHTTPClient(cfg.Upstream.RequestTimeout),
				"openai",
				metrics,
			),
			StreamHTTPClient: observability.WrapHTTPClient(
				openaiupstream.NewStreamingHTTPClient(cfg.Upstream.RequestTimeout),
				"openai",
				metrics,
			),
			UserAgent:         userAgent,
			StreamOpenTimeout: cfg.Upstream.RequestTimeout,
			StreamIdleTimeout: cfg.Upstream.StreamIdleTimeout,
			StreamMaxDuration: cfg.Upstream.StreamMaxDuration,
		},
	)
	if err != nil {
		return modelRoutingDependencies{}, fmt.Errorf(
			"initialize OpenAI upstream client: %w",
			err,
		)
	}

	// 3. Anthropic 普通与流式客户端独立持有传输时限，避免长流继承总请求超时。
	anthropicClient, err := anthropicupstream.NewClient(
		observability.WrapHTTPClient(
			anthropicupstream.NewHTTPClient(cfg.Upstream.RequestTimeout),
			"anthropic",
			metrics,
		),
		userAgent,
	)
	if err != nil {
		return modelRoutingDependencies{}, fmt.Errorf(
			"initialize Anthropic upstream client: %w",
			err,
		)
	}
	anthropicStreamingClient, err := anthropicupstream.NewStreamingClientWithOptions(
		anthropicupstream.StreamingClientOptions{
			HTTPClient: observability.WrapHTTPClient(
				anthropicupstream.NewStreamingHTTPClient(cfg.Upstream.RequestTimeout),
				"anthropic",
				metrics,
			),
			UserAgent:   userAgent,
			OpenTimeout: cfg.Upstream.RequestTimeout,
			IdleTimeout: cfg.Upstream.StreamIdleTimeout,
			MaxDuration: cfg.Upstream.StreamMaxDuration,
		},
	)
	if err != nil {
		return modelRoutingDependencies{}, fmt.Errorf(
			"initialize Anthropic streaming client: %w",
			err,
		)
	}

	// 4. Gemini 使用与 Anthropic 相同的生命周期边界，但保留独立认证和转换实现。
	geminiClient, err := geminiupstream.NewClient(
		observability.WrapHTTPClient(
			geminiupstream.NewHTTPClient(cfg.Upstream.RequestTimeout),
			"gemini",
			metrics,
		),
		userAgent,
	)
	if err != nil {
		return modelRoutingDependencies{}, fmt.Errorf(
			"initialize Gemini upstream client: %w",
			err,
		)
	}
	geminiStreamingClient, err := geminiupstream.NewStreamingClientWithOptions(
		geminiupstream.StreamingClientOptions{
			HTTPClient: observability.WrapHTTPClient(
				geminiupstream.NewStreamingHTTPClient(cfg.Upstream.RequestTimeout),
				"gemini",
				metrics,
			),
			UserAgent:   userAgent,
			OpenTimeout: cfg.Upstream.RequestTimeout,
			IdleTimeout: cfg.Upstream.StreamIdleTimeout,
			MaxDuration: cfg.Upstream.StreamMaxDuration,
		},
	)
	if err != nil {
		return modelRoutingDependencies{}, fmt.Errorf(
			"initialize Gemini streaming client: %w",
			err,
		)
	}

	// 5. 薄适配器把三种原生协议统一为路由服务需要的调用边界。
	openAIAdapter, err := routing.NewOpenAIAdapter(openAIClient)
	if err != nil {
		return modelRoutingDependencies{}, fmt.Errorf(
			"initialize OpenAI routing adapter: %w",
			err,
		)
	}
	anthropicAdapter, err := routing.NewAnthropicAdapter(
		anthropicClient,
		anthropicStreamingClient,
	)
	if err != nil {
		return modelRoutingDependencies{}, fmt.Errorf(
			"initialize Anthropic routing adapter: %w",
			err,
		)
	}
	geminiAdapter, err := routing.NewGeminiAdapter(
		geminiClient,
		geminiStreamingClient,
	)
	if err != nil {
		return modelRoutingDependencies{}, fmt.Errorf(
			"initialize Gemini routing adapter: %w",
			err,
		)
	}
	responseAdapter, err := routing.NewOpenAIResponseAdapter(openAIClient)
	if err != nil {
		return modelRoutingDependencies{}, fmt.Errorf(
			"initialize Responses routing adapter: %w",
			err,
		)
	}

	// 6. 生产选择器使用密码学随机票据完成同优先级渠道的加权不放回排序。
	selector, err := routing.NewSelector(routing.NewCryptoTicketSource())
	if err != nil {
		return modelRoutingDependencies{}, fmt.Errorf(
			"initialize routing selector: %w",
			err,
		)
	}
	circuit, err := routing.NewCircuitBreaker(routing.CircuitOptions{
		FailureThreshold:  cfg.Routing.FailureThreshold,
		OpenDuration:      cfg.Routing.OpenDuration,
		RateLimitDuration: cfg.Routing.RateLimitDuration,
	})
	if err != nil {
		return modelRoutingDependencies{}, fmt.Errorf(
			"initialize routing circuit breaker: %w",
			err,
		)
	}

	// 7. 路由服务集中应用候选读取、尝试次数、总预算、熔断和故障转移。
	router, err := routing.NewService(routing.ServiceOptions{
		Channels:     channels,
		Selector:     selector,
		Circuit:      circuit,
		OpenAI:       openAIAdapter,
		Anthropic:    anthropicAdapter,
		Gemini:       geminiAdapter,
		Responses:    responseAdapter,
		MaxAttempts:  cfg.Routing.MaxAttempts,
		TotalTimeout: cfg.Routing.TotalTimeout,
	})
	if err != nil {
		return modelRoutingDependencies{}, fmt.Errorf(
			"initialize model routing service: %w",
			err,
		)
	}
	return modelRoutingDependencies{OpenAI: openAIClient, Router: router}, nil
}

// run 按依赖顺序组装数据库、身份、令牌、渠道和 HTTP 服务，并执行优雅关闭。
func run(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	// 1. 固定本次进程启动时间，并创建全局共享的指标注册表。
	startedAt := time.Now().UTC()
	metrics := observability.NewMetrics(observability.Info{
		Service: cfg.App.Name,
		Version: cfg.App.Version,
	}, startedAt)

	// 2. 创建数据库连接池并验证连通性。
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

	// 3. 在监听端口前完成全部数据库迁移。
	if err := store.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate persistence: %w", err)
	}
	logger.Info("database migrations complete")

	// 4. 创建密码和后台 JWT 安全组件。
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
	// 5. 注入仓储、密码和 JWT 组件，创建身份服务。
	identityService, err := identity.NewService(store, passwords, tokens)
	if err != nil {
		return fmt.Errorf("initialize identity service: %w", err)
	}
	// 6. 只有成对配置了引导凭据时才尝试幂等创建首位管理员。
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
	// 7. 创建供后续模型接口验证下游调用者的 API 令牌服务。
	apiTokenService, err := apitoken.NewService(store, apitoken.Options{})
	if err != nil {
		return fmt.Errorf("initialize API token service: %w", err)
	}
	// 8. 创建持久化审计服务和进程内入口流量保护。
	auditService, err := audit.NewService(store, audit.Options{})
	if err != nil {
		return fmt.Errorf("initialize audit service: %w", err)
	}
	abuseControls, err := abuse.NewControls(abuse.ControlsOptions{
		LoginIPLimit:           cfg.Abuse.LoginIPLimit,
		LoginIdentityLimit:     cfg.Abuse.LoginIdentityLimit,
		LoginWindow:            cfg.Abuse.LoginWindow,
		ModelIPLimit:           cfg.Abuse.ModelIPLimit,
		ModelTokenLimit:        cfg.Abuse.ModelTokenLimit,
		ModelWindow:            cfg.Abuse.ModelWindow,
		ModelTokenConcurrency:  cfg.Abuse.ModelTokenConcurrency,
		ModelGlobalConcurrency: cfg.Abuse.ModelGlobalConcurrency,
	})
	if err != nil {
		return fmt.Errorf("initialize abuse controls: %w", err)
	}
	// 9. 创建与数据库共享事务仓储的用量预留和结算服务。
	usageService, err := usage.NewService(store, usage.Options{
		ReservationTTL: cfg.Usage.ReservationTTL,
	})
	if err != nil {
		return fmt.Errorf("initialize usage accounting service: %w", err)
	}
	// 10. 创建上游凭据加密器和服务商渠道领域服务。
	credentialCipher, err := credential.New(cfg.Security.ProviderCredentialKey, nil)
	if err != nil {
		return fmt.Errorf("initialize provider credential security: %w", err)
	}
	providerChannelService, err := provider.NewService(store, credentialCipher)
	if err != nil {
		return fmt.Errorf("initialize provider channel service: %w", err)
	}
	// 11. 构造三协议客户端及共享的多渠道路由、熔断和故障转移服务。
	modelRouting, err := newModelRoutingDependencies(cfg, providerChannelService, metrics)
	if err != nil {
		return err
	}

	// 12. 组装 HTTP 路由依赖，再通过统一构造器应用服务器生命周期超时。
	handler := app.NewHandler(app.Dependencies{
		Info:             app.Info{Service: cfg.App.Name, Version: cfg.App.Version},
		Logger:           logger,
		Readiness:        store,
		Metrics:          metrics,
		Identity:         identityService,
		APITokens:        apiTokenService,
		Usage:            usageService,
		Abuse:            abuseControls,
		Audit:            auditService,
		ProviderChannels: providerChannelService,
		OpenAI:           modelRouting.OpenAI,
		Router:           modelRouting.Router,
		WriteTimeout:     cfg.HTTP.WriteTimeout,
		AllowedOrigins:   cfg.HTTP.AllowedOrigins,
	})
	server := newHTTPServer(cfg.HTTP, handler)

	// serveErr 缓冲监听协程的唯一终止结果，避免关闭流程阻塞协程。
	serveErr := make(chan error, 1)
	// 13. 在独立协程中启动阻塞的 HTTP 监听。
	go func() {
		logger.Info("http server listening", "address", cfg.HTTP.Addr, "environment", cfg.App.Env, "version", cfg.App.Version)
		serveErr <- server.ListenAndServe()
	}()

	// 14. 等待监听失败、服务器关闭或操作系统终止信号。
	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve HTTP: %w", err)
	case <-ctx.Done():
		logger.Info("shutdown requested")
	}

	// 15. 优先优雅关闭；超时后强制断开连接并等待监听协程退出。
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
		MaxHeaderBytes:    maxHTTPHeaderBytes,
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
