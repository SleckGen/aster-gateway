package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"aster-gateway/internal/config"
	"aster-gateway/internal/observability"
	"aster-gateway/internal/provider"
)

// modelRoutingResolverStub 为启动装配测试提供不访问数据库的渠道解析边界。
type modelRoutingResolverStub struct{}

// RouteCandidates 返回空候选集合，启动装配不会主动读取该值。
func (modelRoutingResolverStub) RouteCandidates(
	context.Context,
	provider.Kind,
) ([]provider.RouteCandidate, error) {
	// 1. 构造路由服务不应产生任何渠道读取副作用。
	return []provider.RouteCandidate{}, nil
}

// ResolveForKind 返回空解析结果，启动装配不会主动调用该方法。
func (modelRoutingResolverStub) ResolveForKind(
	context.Context,
	string,
	provider.Kind,
) (provider.ResolvedChannel, error) {
	// 1. 该方法仅用于满足生产路由依赖接口。
	return provider.ResolvedChannel{}, nil
}

// TestRunRejectsPersistenceInitializationFailure 验证数据库初始化失败会阻止服务启动。
func TestRunRejectsPersistenceInitializationFailure(t *testing.T) {
	// Arrange：加载默认配置并替换为不存在的数据库驱动。
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}
	cfg.Database.Driver = "missing"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Act：运行服务组装流程。
	err = run(context.Background(), cfg, logger)
	// Assert：错误必须保留持久化初始化阶段上下文。
	if err == nil || !strings.Contains(err.Error(), "initialize persistence") {
		t.Fatalf("run() error = %v", err)
	}
}

// TestNewModelRoutingDependenciesBuildsAllProtocols 验证启动层可以一次构造完整三协议路由。
func TestNewModelRoutingDependenciesBuildsAllProtocols(t *testing.T) {
	// 1. 使用经过默认校验的配置和无副作用渠道解析器。
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	// 2. 构造生产使用的普通、流式客户端及路由依赖。
	metrics := observability.NewMetrics(observability.Info{Service: "aster-gateway", Version: "test"}, time.Now())
	dependencies, err := newModelRoutingDependencies(cfg, modelRoutingResolverStub{}, metrics)

	// 3. 管理模型发现客户端和公共路由服务都必须完整可用。
	if err != nil {
		t.Fatalf("newModelRoutingDependencies() error = %v", err)
	}
	if dependencies.OpenAI == nil || dependencies.Router == nil {
		t.Fatalf("model routing dependencies = %+v", dependencies)
	}
}

// TestNewHTTPServerPreservesLifecycleTimeouts 验证生产服务器完整应用生命周期配置。
func TestNewHTTPServerPreservesLifecycleTimeouts(t *testing.T) {
	// Arrange：构造具有可识别生命周期时限的 HTTP 配置。
	httpConfig := config.HTTP{
		Addr:              "127.0.0.1:8080",
		ReadHeaderTimeout: time.Second,
		ReadTimeout:       2 * time.Second,
		WriteTimeout:      3 * time.Second,
		IdleTimeout:       4 * time.Second,
	}
	handler := http.NotFoundHandler()

	// Act：创建生产服务器。
	server := newHTTPServer(httpConfig, handler)

	// Assert：全部服务器级时限完整保留，并使用传入处理器。
	if server.Addr != httpConfig.Addr ||
		server.Handler == nil ||
		server.ReadHeaderTimeout != httpConfig.ReadHeaderTimeout ||
		server.ReadTimeout != httpConfig.ReadTimeout ||
		server.WriteTimeout != httpConfig.WriteTimeout ||
		server.IdleTimeout != httpConfig.IdleTimeout ||
		server.MaxHeaderBytes != maxHTTPHeaderBytes {
		t.Fatalf("server = %+v", server)
	}
}

// TestShutdownHTTPServerForceClosesAfterTimeout 验证优雅关闭超时后会强制断开连接并回收监听协程。
func TestShutdownHTTPServerForceClosesAfterTimeout(t *testing.T) {
	// Arrange：启动一个会一直等待请求上下文取消的本地 HTTP 处理器。
	requestStarted := make(chan struct{})
	handlerStopped := make(chan struct{})
	server := &http.Server{
		Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(requestStarted)
			<-r.Context().Done()
			close(handlerStopped)
		}),
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()

	clientResult := make(chan error, 1)
	go func() {
		client := &http.Client{Timeout: 2 * time.Second}
		response, requestErr := client.Get("http://" + listener.Addr().String())
		if response != nil {
			_ = response.Body.Close()
		}
		clientResult <- requestErr
	}()

	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP request did not reach the blocking handler")
	}

	// Act：使用极短时限触发优雅关闭超时和强制关闭路径。
	err = shutdownHTTPServer(server, serveErr, 10*time.Millisecond)

	// Assert：返回超时原因，处理器已停止，监听协程结果已被回收。
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdownHTTPServer() error = %v, want context deadline exceeded", err)
	}
	select {
	case <-handlerStopped:
	case <-time.After(2 * time.Second):
		t.Fatal("blocking handler was not stopped after forced close")
	}
	select {
	case extra := <-serveErr:
		t.Fatalf("serve error channel was not drained: %v", extra)
	default:
	}
	select {
	case <-clientResult:
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP client did not observe the forced close")
	}
}
