package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/routing"
	"aster-gateway/internal/usage"
)

// usageLifecycle 管理单次公共模型调用从预留到结算或释放的完整生命周期。
type usageLifecycle struct {
	// service 提供预留状态机持久化能力。
	service *usage.Service
	// reservation 是调用上游前已经成功建立的额度租约。
	reservation usage.Reservation
	// metrics 保存流中最后一份累计用量。
	metrics *usage.Metrics
	// model 保存请求或终止事件提供的实际上游模型名。
	model string
	// closed 表示预留已经结算或释放，延迟清理无需重复操作。
	closed bool
}

// newUsageLifecycle 为已认证调用主体建立输出额度预留。
func newUsageLifecycle(
	ctx context.Context,
	service *usage.Service,
	principal apitoken.Principal,
	operation usage.Operation,
	maxOutputTokens *int64,
) (*usageLifecycle, error) {
	// 1. 关键依赖缺失直接失败关闭，不能在没有计量的情况下调用上游。
	if service == nil {
		return nil, errors.New("usage service is unavailable")
	}
	// 2. 领域服务原子检查令牌当前状态、有限额度和并发预留量。
	reservation, err := service.Reserve(ctx, usage.ReserveInput{
		Principal:       principal,
		Operation:       operation,
		MaxOutputTokens: maxOutputTokens,
	})
	if err != nil {
		return nil, err
	}
	return &usageLifecycle{service: service, reservation: reservation}, nil
}

// settle 使用最终成功路由和累计用量完成一次幂等结算。
func (l *usageLifecycle) settle(ctx context.Context, result routing.Result) error {
	// 1. 已关闭生命周期不会再次改变聚合计数器。
	if l == nil || l.closed {
		return nil
	}
	// 2. 领域服务验证路由元数据、计数守恒和实际输出上限。
	settlementContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if _, err := l.service.Settle(settlementContext, l.reservation, usage.SettlementInput{
		Provider:  result.Provider,
		ChannelID: result.ChannelID,
		Model:     result.Model,
		Metrics:   result.Usage,
	}); err != nil {
		return err
	}
	l.closed = true
	return nil
}

// observeStream 收集内部用量事件并在合法终止事件写出前完成结算。
func (l *usageLifecycle) observeStream(stream *routing.Stream, event routing.StreamEvent) error {
	// 1. 累计用量事件只覆盖旧快照，不累加，防止重复报告造成重复计费。
	if event.Usage != nil {
		metrics := *event.Usage
		l.metrics = &metrics
	}
	if strings.TrimSpace(event.Model) != "" {
		l.model = strings.TrimSpace(event.Model)
	}
	if !event.Done {
		return nil
	}

	// 2. 没有形成可计量结果的 Responses 失败终止会释放预留并继续透传终止事件。
	if l.metrics == nil {
		if l.reservation.Operation == usage.OperationResponses {
			return l.release(context.Background())
		}
		return usage.ErrInvalidMetrics
	}
	// 3. 使用选中流的固定路由元数据，并允许终止事件补充实际模型名。
	info := stream.Info()
	model := l.model
	if model == "" {
		model = info.Model
	}
	return l.settle(context.Background(), routing.Result{
		Provider:  info.Provider,
		ChannelID: info.ChannelID,
		Model:     model,
		Usage:     *l.metrics,
	})
}

// release 归还尚未结算的预留并标记生命周期关闭。
func (l *usageLifecycle) release(ctx context.Context) error {
	// 1. nil 或已关闭生命周期保持幂等成功。
	if l == nil || l.closed {
		return nil
	}
	// 2. 为脱离请求取消的清理设置短截止，避免关闭路径无限等待数据库。
	cleanupContext, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := l.service.Release(cleanupContext, l.reservation); err != nil {
		return err
	}
	l.closed = true
	return nil
}

// releaseDeferred 在处理器退出时兜底释放未完成预留并记录脱敏错误。
func (l *usageLifecycle) releaseDeferred(logger *slog.Logger) {
	// 清理使用独立上下文，即使下游断开仍有机会及时归还额度。
	if err := l.release(context.Background()); err != nil {
		logger.Error("usage reservation release failed", "error", err)
	}
}

// writeUsageReservationError 把预留失败映射为 OpenAI 兼容错误契约。
func writeUsageReservationError(
	w http.ResponseWriter,
	logger *slog.Logger,
	err error,
	param string,
	writeError func(http.ResponseWriter, int, string, string, string, string),
) {
	// 已知额度错误可供客户端稳定处理，内部错误保持脱敏。
	switch {
	case errors.Is(err, usage.ErrOutputLimitRequired):
		writeError(w, http.StatusBadRequest, "maximum output tokens are required", "invalid_request_error", param, "max_output_tokens_required")
	case errors.Is(err, usage.ErrInvalidOutputLimit):
		writeError(w, http.StatusBadRequest, "maximum output tokens are out of range", "invalid_request_error", param, "invalid_value")
	case errors.Is(err, usage.ErrQuotaExceeded):
		writeError(w, http.StatusTooManyRequests, "output token quota is insufficient", "insufficient_quota", "", "insufficient_quota")
	case errors.Is(err, usage.ErrPrincipalUnavailable):
		writeError(w, http.StatusUnauthorized, "invalid API token", "invalid_request_error", "", "invalid_api_key")
	default:
		logger.Error("usage reservation failed", "error", err)
		writeError(w, http.StatusInternalServerError, "gateway request failed", "api_error", "", "internal_error")
	}
}
