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
)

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
