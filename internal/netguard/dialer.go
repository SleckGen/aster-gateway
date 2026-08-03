// Package netguard 提供只允许公网目标的上游拨号和 HTTP 传输安全边界。
package netguard

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"time"
)

const (
	// defaultStageTimeout 是调用方未提供有效阶段时限时使用的安全默认值。
	defaultStageTimeout = 15 * time.Second
	// maxResponseHeaderBytes 限制上游响应头总大小，避免异常服务消耗无界内存。
	maxResponseHeaderBytes int64 = 1 << 20
)

var (
	// ErrUnsafeAddress 表示目标地址不属于允许连接的公网单播范围。
	ErrUnsafeAddress = errors.New("upstream address is not publicly routable")
	// deniedPrefixes 保存即使被标准库视为全局单播也不得访问的特殊用途网段。
	deniedPrefixes = mustParsePrefixes([]string{
		"0.0.0.0/8",
		"10.0.0.0/8",
		"100.64.0.0/10",
		"127.0.0.0/8",
		"169.254.0.0/16",
		"172.16.0.0/12",
		"192.0.0.0/24",
		"192.0.2.0/24",
		"192.88.99.0/24",
		"192.168.0.0/16",
		"198.18.0.0/15",
		"198.51.100.0/24",
		"203.0.113.0/24",
		"224.0.0.0/4",
		"240.0.0.0/4",
		"::/96",
		"::/128",
		"::1/128",
		"64:ff9b::/96",
		"64:ff9b:1::/48",
		"100::/64",
		"100:0:0:1::/64",
		"2001::/32",
		"2001:2::/48",
		"2001:10::/28",
		"2001:20::/28",
		"2001:30::/28",
		"2001:db8::/32",
		"2002::/16",
		"3fff::/20",
		"5f00::/16",
		"fc00::/7",
		"fe80::/10",
		"fec0::/10",
		"ff00::/8",
	})
)

// Resolver 抽象域名解析能力，使生产路径和安全测试使用同一套判定逻辑。
type Resolver interface {
	// LookupNetIP 返回主机名对应的全部 IP 地址，并遵守调用上下文。
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

// ContextDialer 抽象最终 TCP 拨号能力，便于测试断言实际目标已经过审核。
type ContextDialer interface {
	// DialContext 连接指定网络和数字地址，并遵守调用上下文。
	DialContext(context.Context, string, string) (net.Conn, error)
}

// GuardedDialer 在每次连接前重新解析并拒绝全部非公网目标。
type GuardedDialer struct {
	// Resolver 提供 DNS 查询；空值使用系统解析器。
	Resolver Resolver
	// Dialer 建立经过审核的连接；空值使用带安全时限的标准拨号器。
	Dialer ContextDialer
}

// DialContext 校验目标主机的全部解析结果，并只拨号已经审核的数字 IP。
func (d GuardedDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	// 1. 拆分标准 host:port，拒绝缺失主机或端口的异常传输请求。
	host, port, err := net.SplitHostPort(address)
	if err != nil || host == "" || port == "" {
		return nil, fmt.Errorf("validate upstream address: %w", ErrUnsafeAddress)
	}

	// 2. IP 字面量直接进入公网判定；域名在每次拨号时重新解析以抵御 DNS 重绑定。
	addresses := make([]netip.Addr, 0, 1)
	if literal, parseErr := netip.ParseAddr(host); parseErr == nil {
		addresses = append(addresses, literal)
	} else {
		resolver := d.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		addresses, err = resolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("resolve upstream address: %w", err)
		}
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("resolve upstream address: no addresses returned")
	}

	// 3. 全部解析结果必须为公网地址；混合结果整体拒绝，不能依赖随机选择规避校验。
	reviewedAddresses := make([]netip.Addr, 0, len(addresses))
	for _, resolved := range addresses {
		if !IsPublicAddress(resolved) {
			return nil, fmt.Errorf("validate upstream address: %w", ErrUnsafeAddress)
		}
		// 审核结果统一去除 IPv4 映射包装，底层不会再看到另一种地址表示。
		reviewedAddresses = append(reviewedAddresses, resolved.Unmap())
	}

	// 4. 只把审核后的数字 IP 交给底层拨号器，并在双栈首地址不可达时尝试其他已审核结果。
	dialer := d.Dialer
	if dialer == nil {
		dialer = &net.Dialer{Timeout: defaultStageTimeout, KeepAlive: 30 * time.Second}
	}
	var lastErr error
	compatibleAddresses := 0
	for _, reviewed := range reviewedAddresses {
		// tcp4 和 tcp6 请求只尝试对应地址族；普通 tcp 可以按解析顺序尝试全部地址。
		if (network == "tcp4" && !reviewed.Is4()) || (network == "tcp6" && !reviewed.Is6()) {
			continue
		}
		compatibleAddresses++
		connection, dialErr := dialer.DialContext(
			ctx,
			network,
			net.JoinHostPort(reviewed.String(), port),
		)
		if dialErr == nil {
			return connection, nil
		}
		lastErr = dialErr
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
	}
	if compatibleAddresses == 0 {
		return nil, errors.New("resolve upstream address: no compatible addresses returned")
	}
	return nil, fmt.Errorf("dial reviewed upstream address: %w", lastErr)
}

// IsPublicAddress 判断地址是否属于允许访问的公网单播范围。
func IsPublicAddress(address netip.Addr) bool {
	// 1. 无效地址和带区域标识的地址不能作为公网服务目标。
	if !address.IsValid() || address.Zone() != "" {
		return false
	}
	// 2. IPv4 映射 IPv6 必须按真实 IPv4 网段判断，避免表示形式绕过。
	address = address.Unmap()
	if !address.IsGlobalUnicast() {
		return false
	}
	// 3. 显式拒绝私网、文档、基准测试和协议保留网段。
	for _, prefix := range deniedPrefixes {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}

// NewTransport 创建禁用环境代理、限制 TLS 与响应头并执行公网拨号校验的传输层。
func NewTransport(stageTimeout time.Duration) *http.Transport {
	// 1. 无效时限回退固定安全值，避免异常调用构造出无边界传输。
	if stageTimeout <= 0 {
		stageTimeout = defaultStageTimeout
	}
	// 2. 标准拨号器同时承担连接时限和 keep-alive 配置。
	baseDialer := &net.Dialer{Timeout: stageTimeout, KeepAlive: 30 * time.Second}
	guardedDialer := GuardedDialer{Resolver: net.DefaultResolver, Dialer: baseDialer}
	// 3. 克隆标准传输以保留连接池与 HTTP/2 参数，再覆盖所有安全敏感字段。
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = guardedDialer.DialContext
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	transport.TLSHandshakeTimeout = stageTimeout
	transport.ResponseHeaderTimeout = stageTimeout
	transport.MaxResponseHeaderBytes = maxResponseHeaderBytes
	transport.ForceAttemptHTTP2 = true
	return transport
}

// mustParsePrefixes 把源码内固定 CIDR 转换为启动后只读的前缀集合。
func mustParsePrefixes(values []string) []netip.Prefix {
	// 1. 固定容量避免初始化过程中的多余扩容。
	prefixes := make([]netip.Prefix, 0, len(values))
	for _, value := range values {
		// 2. 源码常量错误属于不可恢复的开发错误，应在测试或启动时立即暴露。
		prefixes = append(prefixes, netip.MustParsePrefix(value))
	}
	return prefixes
}
