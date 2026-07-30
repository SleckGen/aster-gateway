package routing

import (
	"context"
	"errors"
	"net/http"
	"testing"

	anthropicupstream "aster-gateway/internal/upstream/anthropic"
	geminiupstream "aster-gateway/internal/upstream/gemini"
	openaiupstream "aster-gateway/internal/upstream/openai"
)

// TestClassifyAdapterErrorHonorsCancellationAndHTTPOverrides 验证父取消及跨协议状态码覆盖。
func TestClassifyAdapterErrorHonorsCancellationAndHTTPOverrides(t *testing.T) {
	// 1. 父取消必须压过适配器返回的渠道故障。
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	classified := classifyAdapterError(
		parent,
		&openaiupstream.Error{Kind: openaiupstream.ErrUnavailable},
	)
	if !errors.Is(classified.err, context.Canceled) ||
		classified.retry ||
		classified.disposition != dispositionAbandon {
		t.Fatalf("canceled classification = %+v", classified)
	}

	// 2. 三类协议的 408/504 都固定归入可切换健康超时。
	timeoutErrors := []error{
		&openaiupstream.Error{
			Kind:       openaiupstream.ErrInvalidResponse,
			StatusCode: http.StatusRequestTimeout,
		},
		&anthropicupstream.Error{
			Kind:       anthropicupstream.ErrUnavailable,
			StatusCode: http.StatusGatewayTimeout,
		},
		&geminiupstream.Error{
			Kind:       geminiupstream.ErrUnavailable,
			StatusCode: http.StatusRequestTimeout,
		},
	}
	for _, timeoutErr := range timeoutErrors {
		classified = classifyAdapterError(context.Background(), timeoutErr)
		assertHealthClassification(t, classified, ErrTimeout)
	}

	// 3. Anthropic 529 无论旧适配器种类如何都表示过载不可用。
	classified = classifyAdapterError(
		context.Background(),
		&anthropicupstream.Error{
			Kind:       anthropicupstream.ErrInvalidResponse,
			StatusCode: 529,
		},
	)
	assertHealthClassification(t, classified, ErrUnavailable)
}

// TestClassifyAdapterErrorSeparatesRejectionAndChannelFailures 验证普通 4xx 与认证、限流、RPC 覆盖分离。
func TestClassifyAdapterErrorSeparatesRejectionAndChannelFailures(t *testing.T) {
	// 1. 普通上游 4xx 不切换，并通过成功许可证明渠道可达。
	classified := classifyAdapterError(
		context.Background(),
		&openaiupstream.Error{
			Kind:       openaiupstream.ErrInvalidResponse,
			StatusCode: http.StatusBadRequest,
		},
	)
	if !errors.Is(classified.err, ErrProviderRejected) ||
		classified.retry ||
		classified.disposition != dispositionSuccess {
		t.Fatalf("provider rejection classification = %+v", classified)
	}

	// 2. 认证和限流分别触发立即打开与独立冷却，并允许切换。
	classified = classifyAdapterError(
		context.Background(),
		&anthropicupstream.Error{
			Kind:       anthropicupstream.ErrAuthentication,
			StatusCode: http.StatusUnauthorized,
		},
	)
	assertChannelFailureClassification(
		t,
		classified,
		ErrAuthentication,
		FailureAuthentication,
	)
	classified = classifyAdapterError(
		context.Background(),
		&openaiupstream.Error{
			Kind:       openaiupstream.ErrRateLimited,
			StatusCode: http.StatusTooManyRequests,
		},
	)
	assertChannelFailureClassification(
		t,
		classified,
		ErrRateLimited,
		FailureRateLimited,
	)

	// 3. Gemini 已解析的 RPC 分类优先于表层普通 400 状态。
	classified = classifyAdapterError(
		context.Background(),
		&geminiupstream.Error{
			Kind:       geminiupstream.ErrUnavailable,
			StatusCode: http.StatusBadRequest,
			RPCStatus:  "UNAVAILABLE",
		},
	)
	assertHealthClassification(t, classified, ErrUnavailable)
}

// TestClassifyAnthropicStreamErrors 验证流内机器类型使用与 HTTP 相同的熔断策略。
func TestClassifyAnthropicStreamErrors(t *testing.T) {
	// 1. 受支持流错误类型覆盖认证、限流、过载和普通请求拒绝。
	tests := []struct {
		// name 是子测试名称。
		name string
		// upstreamType 是 Anthropic error 事件类型。
		upstreamType string
		// kind 是期望公共分类。
		kind error
		// retry 是期望切换决定。
		retry bool
		// disposition 是期望许可终结路径。
		disposition permitDisposition
		// failureKind 是期望熔断失败类型。
		failureKind FailureKind
	}{
		{
			name:         "authentication",
			upstreamType: "authentication_error",
			kind:         ErrAuthentication,
			retry:        true,
			disposition:  dispositionFailure,
			failureKind:  FailureAuthentication,
		},
		{
			name:         "rate limit",
			upstreamType: "rate_limit_error",
			kind:         ErrRateLimited,
			retry:        true,
			disposition:  dispositionFailure,
			failureKind:  FailureRateLimited,
		},
		{
			name:         "overloaded",
			upstreamType: "overloaded_error",
			kind:         ErrUnavailable,
			retry:        true,
			disposition:  dispositionFailure,
			failureKind:  FailureHealth,
		},
		{
			name:         "request rejected",
			upstreamType: "invalid_request_error",
			kind:         ErrProviderRejected,
			disposition:  dispositionSuccess,
		},
		{
			name:         "unknown protocol error",
			upstreamType: "future_error",
			kind:         ErrInvalidResponse,
			retry:        true,
			disposition:  dispositionFailure,
			failureKind:  FailureHealth,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// 2. 流错误必须通过稳定 Kind 和受限 Type 组合分类。
			classified := classifyAdapterError(
				context.Background(),
				&anthropicupstream.Error{
					Kind: anthropicupstream.ErrStreamError,
					Type: test.upstreamType,
				},
			)
			if !errors.Is(classified.err, test.kind) ||
				classified.retry != test.retry ||
				classified.disposition != test.disposition ||
				classified.failureKind != test.failureKind {
				t.Fatalf("classification = %+v", classified)
			}
		})
	}
}

// assertHealthClassification 检查可切换健康故障的完整许可决策。
func assertHealthClassification(
	t *testing.T,
	classified classifiedFailure,
	kind error,
) {
	// 1. 健康故障必须同时包含稳定错误、重试和 FailureHealth。
	t.Helper()
	assertChannelFailureClassification(
		t,
		classified,
		kind,
		FailureHealth,
	)
}

// assertChannelFailureClassification 检查具有熔断副作用的统一分类。
func assertChannelFailureClassification(
	t *testing.T,
	classified classifiedFailure,
	kind error,
	failureKind FailureKind,
) {
	// 1. 所有渠道失败都允许切换，并使用显式 Failure 许可路径。
	t.Helper()
	if !errors.Is(classified.err, kind) ||
		!classified.retry ||
		classified.disposition != dispositionFailure ||
		classified.failureKind != failureKind {
		t.Fatalf("classification = %+v", classified)
	}
}
