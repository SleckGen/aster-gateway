package abuse

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// DefaultMaxTrackedKeys 是每种速率维度最多保留的活动键数量。
const DefaultMaxTrackedKeys = 10000

// ControlsOptions 汇总应用四个速率维度和模型并发维度的配置。
type ControlsOptions struct {
	// LoginIPLimit 是单来源登录窗口上限。
	LoginIPLimit int
	// LoginIdentityLimit 是单来源和邮箱组合的登录窗口上限。
	LoginIdentityLimit int
	// LoginWindow 是两个登录限制器共享的窗口长度。
	LoginWindow time.Duration
	// ModelIPLimit 是单来源模型请求窗口上限。
	ModelIPLimit int
	// ModelTokenLimit 是单个有效 API 令牌的模型请求窗口上限。
	ModelTokenLimit int
	// ModelWindow 是两个模型限制器共享的窗口长度。
	ModelWindow time.Duration
	// ModelGlobalConcurrency 是进程模型请求总在途上限。
	ModelGlobalConcurrency int
	// ModelTokenConcurrency 是单 API 令牌模型请求在途上限。
	ModelTokenConcurrency int
	// MaxTrackedKeys 是每个速率限制器允许跟踪的最大键数。
	MaxTrackedKeys int
	// Now 为全部速率限制器提供一致的可测试时钟。
	Now func() time.Time
}

// Controls 封装登录和模型入口使用的全部滥用防护原语。
type Controls struct {
	// loginIP 限制来源地址的登录总尝试。
	loginIP *FixedWindowLimiter
	// loginIdentity 限制来源地址和规范化邮箱组合的尝试。
	loginIdentity *FixedWindowLimiter
	// modelIP 限制来源地址的模型接口总尝试。
	modelIP *FixedWindowLimiter
	// modelToken 限制有效 API 令牌的模型接口尝试。
	modelToken *FixedWindowLimiter
	// modelConcurrency 限制有效 API 令牌和进程的模型在途请求。
	modelConcurrency *ConcurrencyLimiter
}

// NewControls 创建共享时钟和键容量边界的完整滥用防护集合。
func NewControls(options ControlsOptions) (*Controls, error) {
	// 1. 零键容量使用安全默认值，其余业务上限必须由配置层提供正值。
	if options.MaxTrackedKeys == 0 {
		options.MaxTrackedKeys = DefaultMaxTrackedKeys
	}
	if options.LoginIPLimit <= 0 || options.LoginIdentityLimit <= 0 || options.LoginWindow <= 0 ||
		options.ModelIPLimit <= 0 || options.ModelTokenLimit <= 0 || options.ModelWindow <= 0 {
		return nil, errors.New("abuse control options are invalid")
	}
	// 2. 四个限制器独立计数，避免一个高流量维度挤占其他安全维度的键空间。
	newRate := func(limit int, window time.Duration) (*FixedWindowLimiter, error) {
		return NewFixedWindowLimiter(FixedWindowOptions{
			Limit: limit, Window: window, MaxKeys: options.MaxTrackedKeys, Now: options.Now,
		})
	}
	loginIP, err := newRate(options.LoginIPLimit, options.LoginWindow)
	if err != nil {
		return nil, err
	}
	loginIdentity, err := newRate(options.LoginIdentityLimit, options.LoginWindow)
	if err != nil {
		return nil, err
	}
	modelIP, err := newRate(options.ModelIPLimit, options.ModelWindow)
	if err != nil {
		return nil, err
	}
	modelToken, err := newRate(options.ModelTokenLimit, options.ModelWindow)
	if err != nil {
		return nil, err
	}
	concurrency, err := NewConcurrencyLimiter(
		options.ModelGlobalConcurrency,
		options.ModelTokenConcurrency,
	)
	if err != nil {
		return nil, err
	}
	return &Controls{
		loginIP: loginIP, loginIdentity: loginIdentity,
		modelIP: modelIP, modelToken: modelToken, modelConcurrency: concurrency,
	}, nil
}

// LoginIdentityKey 生成不暴露邮箱原文的来源和身份组合键。
func LoginIdentityKey(sourceIP, email string) string {
	// 小写并清理邮箱，使大小写和无意义首尾空白共享失败预算。
	digest := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return sourceIP + ":" + hex.EncodeToString(digest[:])
}

// AllowLoginIP 判断来源地址是否仍有登录尝试预算。
func (c *Controls) AllowLoginIP(sourceIP string) Decision {
	return c.loginIP.Allow(sourceIP)
}

// AllowLoginIdentity 判断来源地址和邮箱组合是否仍有登录尝试预算。
func (c *Controls) AllowLoginIdentity(key string) Decision {
	return c.loginIdentity.Allow(key)
}

// ResetLoginIdentity 在成功登录后清除当前组合的失败窗口。
func (c *Controls) ResetLoginIdentity(key string) {
	c.loginIdentity.Reset(key)
}

// AllowModelIP 判断来源地址是否仍有公共模型请求预算。
func (c *Controls) AllowModelIP(sourceIP string) Decision {
	return c.modelIP.Allow(sourceIP)
}

// AllowModelToken 判断有效 API 令牌是否仍有公共模型请求预算。
func (c *Controls) AllowModelToken(tokenID string) Decision {
	return c.modelToken.Allow(tokenID)
}

// AcquireModel 尝试取得单令牌和进程级模型并发许可。
func (c *Controls) AcquireModel(tokenID string) (func(), bool) {
	return c.modelConcurrency.Acquire(tokenID)
}
