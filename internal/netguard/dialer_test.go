package netguard

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"
)

// resolverStub 为拨号测试返回固定解析结果或错误。
type resolverStub struct {
	// addresses 是 LookupNetIP 返回的固定地址集合。
	addresses []netip.Addr
	// err 是 LookupNetIP 返回的固定错误。
	err error
}

// LookupNetIP 返回测试预设结果，并在上下文取消时优先返回取消原因。
func (r resolverStub) LookupNetIP(ctx context.Context, _, _ string) ([]netip.Addr, error) {
	// 1. 取消上下文不得继续提供可能被拨号的地址。
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r.addresses, r.err
}

// dialerStub 记录最终数字地址并返回内存连接。
type dialerStub struct {
	// calls 记录实际拨号次数。
	calls int
	// address 记录最近一次实际拨号地址。
	address string
	// peer 保存内存连接对端供测试清理。
	peer net.Conn
}

// fallbackDialerStub 让首个地址失败、第二个地址成功以验证双栈回退。
type fallbackDialerStub struct {
	// addresses 按调用顺序记录全部数字目标。
	addresses []string
	// peer 保存成功内存连接的对端供测试清理。
	peer net.Conn
}

// DialContext 在第一次调用返回固定错误，后续调用返回内存连接。
func (d *fallbackDialerStub) DialContext(_ context.Context, _, address string) (net.Conn, error) {
	// 1. 所有调用先记录地址，确保回退只使用已审核的解析结果。
	d.addresses = append(d.addresses, address)
	if len(d.addresses) == 1 {
		return nil, errors.New("first address is unreachable")
	}
	client, peer := net.Pipe()
	d.peer = peer
	return client, nil
}

// DialContext 记录已审核地址并建立不访问真实网络的内存连接。
func (d *dialerStub) DialContext(_ context.Context, _, address string) (net.Conn, error) {
	// 1. 每次调用都覆盖最近地址并增加计数。
	d.calls++
	d.address = address
	client, peer := net.Pipe()
	d.peer = peer
	return client, nil
}

// TestIsPublicAddressClassifiesSpecialNetworks 验证各种非公网表示形式无法绕过地址分类。
func TestIsPublicAddressClassifiesSpecialNetworks(t *testing.T) {
	// cases 覆盖公网、私网、保留、文档和 IPv4 映射 IPv6 地址。
	cases := []struct {
		// value 是待判断的 IP 字面量。
		value string
		// public 是期望的公网判断结果。
		public bool
	}{
		{value: "8.8.8.8", public: true},
		{value: "2606:4700:4700::1111", public: true},
		{value: "127.0.0.1", public: false},
		{value: "10.20.30.40", public: false},
		{value: "100.64.0.1", public: false},
		{value: "169.254.169.254", public: false},
		{value: "192.0.2.1", public: false},
		{value: "198.18.0.1", public: false},
		{value: "::1", public: false},
		{value: "fc00::1", public: false},
		{value: "2001:db8::1", public: false},
		{value: "2002:0a00:1::1", public: false},
		{value: "3fff::1", public: false},
		{value: "5f00::1", public: false},
		{value: "64:ff9b::7f00:1", public: false},
		{value: "::ffff:127.0.0.1", public: false},
	}
	for _, testCase := range cases {
		// Act：解析固定字面量并通过生产分类函数判断。
		address := netip.MustParseAddr(testCase.value)
		if actual := IsPublicAddress(address); actual != testCase.public {
			t.Fatalf("IsPublicAddress(%q) = %t, want %t", testCase.value, actual, testCase.public)
		}
	}
}

// TestGuardedDialerUsesOnlyReviewedNumericAddress 验证域名通过校验后不会被底层再次解析。
func TestGuardedDialerUsesOnlyReviewedNumericAddress(t *testing.T) {
	// Arrange：解析器只返回公网地址，底层拨号器记录目标。
	base := &dialerStub{}
	dialer := GuardedDialer{
		Resolver: resolverStub{addresses: []netip.Addr{netip.MustParseAddr("8.8.8.8")}},
		Dialer:   base,
	}

	// Act：使用域名形式发起一次内存拨号。
	connection, err := dialer.DialContext(context.Background(), "tcp", "api.example.com:443")
	if err != nil {
		t.Fatalf("DialContext() error = %v", err)
	}
	t.Cleanup(func() {
		_ = connection.Close()
		_ = base.peer.Close()
	})

	// Assert：底层只看到固定数字 IP 和原端口。
	if base.calls != 1 || base.address != "8.8.8.8:443" {
		t.Fatalf("dial calls = %d, address = %q", base.calls, base.address)
	}
}

// TestGuardedDialerFallsBackAcrossReviewedAddresses 验证首个公网地址不可达时仍保留正常双栈可用性。
func TestGuardedDialerFallsBackAcrossReviewedAddresses(t *testing.T) {
	// Arrange：两个解析结果均为公网，底层拨号器固定让第一项失败。
	base := &fallbackDialerStub{}
	dialer := GuardedDialer{
		Resolver: resolverStub{addresses: []netip.Addr{
			netip.MustParseAddr("2606:4700:4700::1111"),
			netip.MustParseAddr("8.8.8.8"),
		}},
		Dialer: base,
	}

	// Act：普通 TCP 连接可以依次尝试两个已审核地址。
	connection, err := dialer.DialContext(context.Background(), "tcp", "api.example.com:443")
	if err != nil {
		t.Fatalf("DialContext() error = %v", err)
	}
	t.Cleanup(func() {
		_ = connection.Close()
		_ = base.peer.Close()
	})

	// Assert：第二次调用使用公网 IPv4 字面量，没有把域名交回底层解析。
	if len(base.addresses) != 2 ||
		base.addresses[0] != "[2606:4700:4700::1111]:443" ||
		base.addresses[1] != "8.8.8.8:443" {
		t.Fatalf("dial addresses = %#v", base.addresses)
	}
}

// TestGuardedDialerRejectsMixedDNSBeforeDial 验证混合公网和私网解析结果整体失败。
func TestGuardedDialerRejectsMixedDNSBeforeDial(t *testing.T) {
	// Arrange：攻击域名同时解析到公网和本机地址。
	base := &dialerStub{}
	dialer := GuardedDialer{
		Resolver: resolverStub{addresses: []netip.Addr{
			netip.MustParseAddr("8.8.8.8"),
			netip.MustParseAddr("127.0.0.1"),
		}},
		Dialer: base,
	}

	// Act：执行连接校验。
	connection, err := dialer.DialContext(context.Background(), "tcp", "rebind.example.com:443")

	// Assert：返回可分类安全错误，底层拨号从未发生。
	if connection != nil || !errors.Is(err, ErrUnsafeAddress) || base.calls != 0 {
		t.Fatalf("connection = %v, error = %v, calls = %d", connection, err, base.calls)
	}
}

// TestGuardedDialerRejectsPrivateLiteralWithoutDNS 验证直接私网 IP 同样无法进入底层拨号。
func TestGuardedDialerRejectsPrivateLiteralWithoutDNS(t *testing.T) {
	// Arrange：解析器即使配置公网值也不应参与字面量处理。
	base := &dialerStub{}
	dialer := GuardedDialer{
		Resolver: resolverStub{addresses: []netip.Addr{netip.MustParseAddr("8.8.8.8")}},
		Dialer:   base,
	}

	// Act：尝试连接云元数据链路本地地址。
	connection, err := dialer.DialContext(context.Background(), "tcp", "169.254.169.254:80")

	// Assert：连接在底层调用前被阻止。
	if connection != nil || !errors.Is(err, ErrUnsafeAddress) || base.calls != 0 {
		t.Fatalf("connection = %v, error = %v, calls = %d", connection, err, base.calls)
	}
}

// TestGuardedDialerPreservesContextCancellation 验证取消原因不会被错误转换为地址安全错误。
func TestGuardedDialerPreservesContextCancellation(t *testing.T) {
	// Arrange：在域名解析前取消上下文。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dialer := GuardedDialer{Resolver: resolverStub{}}

	// Act：连接请求应立即终止。
	connection, err := dialer.DialContext(ctx, "tcp", "api.example.com:443")

	// Assert：调用方可以继续通过 errors.Is 识别取消原因。
	if connection != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("connection = %v, error = %v", connection, err)
	}
}

// TestNewTransportUsesHardenedDefaults 验证所有上游客户端共用的传输安全默认值。
func TestNewTransportUsesHardenedDefaults(t *testing.T) {
	// Act：使用可识别阶段时限创建传输。
	stageTimeout := 7 * time.Second
	transport := NewTransport(stageTimeout)

	// Assert：代理、TLS、响应头和阶段边界全部符合安全设计。
	if transport.Proxy != nil ||
		transport.DialContext == nil ||
		transport.TLSClientConfig == nil ||
		transport.TLSClientConfig.MinVersion != tls.VersionTLS12 ||
		transport.TLSHandshakeTimeout != stageTimeout ||
		transport.ResponseHeaderTimeout != stageTimeout ||
		transport.MaxResponseHeaderBytes != maxResponseHeaderBytes ||
		!transport.ForceAttemptHTTP2 {
		t.Fatalf("transport = %+v", transport)
	}
}
