package provider

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"aster-gateway/internal/credential"
)

// memoryStore 为渠道服务测试提供最小内存仓储。
type memoryStore struct {
	// channels 按渠道 ID 保存测试实体。
	channels map[string]Channel
}

// openTrackingProtector 记录测试期间是否尝试解密渠道凭据。
type openTrackingProtector struct {
	// openCalls 统计 Open 方法被调用的次数。
	openCalls int
}

// Seal 返回仅用于协议守卫测试的固定密文。
func (p *openTrackingProtector) Seal(_, _ string) (string, error) {
	// 1. 该测试不验证加密实现，因此返回不包含输入内容的固定占位值。
	return "sealed-test-credential", nil
}

// Open 记录解密尝试并返回测试凭据。
func (p *openTrackingProtector) Open(_, _ string) (string, error) {
	// 1. 增加调用计数，供测试确认协议不匹配时不会触达解密边界。
	p.openCalls++
	return "opened-test-credential", nil
}

// CreateProviderChannel 保存渠道并补充固定测试时间。
func (s *memoryStore) CreateProviderChannel(_ context.Context, channel Channel) (Channel, error) {
	// 模拟名称大小写不敏感唯一约束。
	for _, current := range s.channels {
		if strings.EqualFold(current.Name, channel.Name) {
			return Channel{}, ErrNameConflict
		}
	}
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	channel.CreatedAt = now
	channel.UpdatedAt = now
	channel.CredentialConfigured = channel.EncryptedCredential != ""
	s.channels[channel.ID] = channel
	return channel, nil
}

// ListProviderChannels 返回全部内存渠道。
func (s *memoryStore) ListProviderChannels(context.Context) ([]Channel, error) {
	// 测试只创建单一渠道，无需额外排序。
	channels := make([]Channel, 0, len(s.channels))
	for _, channel := range s.channels {
		channels = append(channels, channel)
	}
	return channels, nil
}

// ProviderChannelByID 按 ID 返回测试渠道。
func (s *memoryStore) ProviderChannelByID(_ context.Context, id string) (Channel, error) {
	// 缺失 ID 返回稳定领域错误。
	channel, ok := s.channels[id]
	if !ok {
		return Channel{}, ErrChannelNotFound
	}
	return channel, nil
}

// SoleActiveProviderChannel 返回测试内存中指定服务商唯一的启用渠道。
func (s *memoryStore) SoleActiveProviderChannel(_ context.Context, kind Kind) (Channel, error) {
	// candidates 只收集匹配服务商且已经启用的渠道。
	candidates := make([]Channel, 0, 2)
	for _, channel := range s.channels {
		if channel.Provider == kind && channel.Status == StatusActive {
			candidates = append(candidates, channel)
			if len(candidates) == 2 {
				break
			}
		}
	}
	// 与 SQL 仓储保持相同的无候选、唯一和歧义语义。
	switch len(candidates) {
	case 0:
		return Channel{}, ErrNoActiveChannel
	case 1:
		return candidates[0], nil
	default:
		return Channel{}, ErrAmbiguousActiveChannels
	}
}

// UpdateProviderChannelStatus 更新测试渠道状态。
func (s *memoryStore) UpdateProviderChannelStatus(_ context.Context, id string, status Status) (Channel, error) {
	// 复用查询语义区分不存在渠道。
	channel, ok := s.channels[id]
	if !ok {
		return Channel{}, ErrChannelNotFound
	}
	channel.Status = status
	s.channels[id] = channel
	return channel, nil
}

// UpdateProviderChannelCredential 替换测试渠道密文。
func (s *memoryStore) UpdateProviderChannelCredential(_ context.Context, id, encrypted string) error {
	// 只对已存在渠道执行替换。
	channel, ok := s.channels[id]
	if !ok {
		return ErrChannelNotFound
	}
	channel.EncryptedCredential = encrypted
	channel.CredentialConfigured = encrypted != ""
	s.channels[id] = channel
	return nil
}

// TestServiceCredentialLifecycle 验证创建、启用、解析和凭据轮换完整流程。
func TestServiceCredentialLifecycle(t *testing.T) {
	// Arrange：创建真实加密器和内存仓储。
	protector, err := credential.New([]byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatalf("credential.New() error = %v", err)
	}
	store := &memoryStore{channels: make(map[string]Channel)}
	service, err := NewService(store, protector)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	first := "test-provider-secret-first"

	// Act：创建默认禁用渠道。
	created, err := service.Create(context.Background(), CreateInput{
		Name:       " OpenAI primary ",
		Provider:   KindOpenAI,
		BaseURL:    "https://api.openai.com/v1/",
		Credential: first,
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	// Assert：元数据已规范化，持久化对象不含明文。
	stored := store.channels[created.ID]
	if created.Status != StatusDisabled ||
		created.Name != "OpenAI primary" ||
		created.BaseURL != "https://api.openai.com/v1" ||
		strings.Contains(stored.EncryptedCredential, first) {
		t.Fatalf("unsafe created channel: %+v", created)
	}
	if _, err := service.Resolve(context.Background(), created.ID); !errors.Is(err, ErrChannelDisabled) {
		t.Fatalf("disabled Resolve() error = %v", err)
	}

	// Act：启用渠道并轮换凭据。
	if _, err := service.SetStatus(context.Background(), created.ID, StatusActive); err != nil {
		t.Fatalf("SetStatus() error = %v", err)
	}
	resolved, err := service.Resolve(context.Background(), created.ID)
	if err != nil || resolved.Credential != first {
		t.Fatalf("Resolve() = %+v, %v", resolved.Channel, err)
	}
	sole, err := service.ResolveSoleActive(context.Background(), KindOpenAI)
	if err != nil || sole.Channel.ID != created.ID || sole.Credential != first {
		t.Fatalf("ResolveSoleActive() = %+v, %v", sole.Channel, err)
	}
	second := "test-provider-secret-second"
	oldEnvelope := store.channels[created.ID].EncryptedCredential
	if err := service.RotateCredential(context.Background(), created.ID, second); err != nil {
		t.Fatalf("RotateCredential() error = %v", err)
	}
	resolved, err = service.Resolve(context.Background(), created.ID)

	// Assert：新密文和解析值已经替换旧凭据。
	if err != nil ||
		resolved.Credential != second ||
		store.channels[created.ID].EncryptedCredential == oldEnvelope {
		t.Fatalf("rotated Resolve() = %+v, %v", resolved.Channel, err)
	}
}

// TestServiceAnthropicChannelLifecycle 验证 Anthropic 渠道可以创建、更新并按协议安全解析。
func TestServiceAnthropicChannelLifecycle(t *testing.T) {
	// 1. 创建真实凭据保护器和内存仓储，确保测试覆盖完整加解密边界。
	protector, err := credential.New([]byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatalf("credential.New() error = %v", err)
	}
	store := &memoryStore{channels: make(map[string]Channel)}
	service, err := NewService(store, protector)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	if !KindOpenAI.Valid() || !KindAnthropic.Valid() || !KindGemini.Valid() || Kind("unknown").Valid() {
		t.Fatal("provider kind validation does not match supported protocols")
	}

	// 2. 创建默认禁用的 Anthropic 渠道并确认协议和地址完成规范化。
	firstCredential := "test-anthropic-secret-first"
	created, err := service.Create(context.Background(), CreateInput{
		Name:       " Anthropic primary ",
		Provider:   KindAnthropic,
		BaseURL:    "https://api.anthropic.com/v1/",
		Credential: firstCredential,
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if created.Provider != KindAnthropic ||
		created.Status != StatusDisabled ||
		created.BaseURL != "https://api.anthropic.com/v1" {
		t.Fatalf("created Anthropic channel = %+v", created)
	}

	// 3. 启用渠道后，匹配协议可以取得凭据，错误协议在解密适配器边界前被拒绝。
	if _, err := service.SetStatus(context.Background(), created.ID, StatusActive); err != nil {
		t.Fatalf("SetStatus() error = %v", err)
	}
	resolved, err := service.ResolveForKind(context.Background(), created.ID, KindAnthropic)
	if err != nil || resolved.Credential != firstCredential {
		t.Fatalf("ResolveForKind(anthropic) = %+v, %v", resolved.Channel, err)
	}
	if _, err := service.ResolveForKind(context.Background(), created.ID, KindOpenAI); !errors.Is(err, ErrProviderOperationUnsupported) {
		t.Fatalf("ResolveForKind(openai) error = %v", err)
	}

	// 4. 凭据轮换继续复用通用渠道更新流程，并返回新的 Anthropic 凭据。
	secondCredential := "test-anthropic-secret-second"
	if err := service.RotateCredential(context.Background(), created.ID, secondCredential); err != nil {
		t.Fatalf("RotateCredential() error = %v", err)
	}
	resolved, err = service.ResolveForKind(context.Background(), created.ID, KindAnthropic)
	if err != nil || resolved.Credential != secondCredential {
		t.Fatalf("rotated ResolveForKind() = %+v, %v", resolved.Channel, err)
	}
}

// TestServiceGeminiChannelLifecycle 验证 Gemini 渠道可以创建、启用并按协议安全解析。
func TestServiceGeminiChannelLifecycle(t *testing.T) {
	// 1. 创建真实凭据保护器和内存仓储，覆盖 Gemini 渠道的完整加解密边界。
	protector, err := credential.New([]byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatalf("credential.New() error = %v", err)
	}
	store := &memoryStore{channels: make(map[string]Channel)}
	service, err := NewService(store, protector)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	// 2. 创建默认禁用的 Gemini 渠道，并确认协议、名称和根地址均完成规范化。
	geminiCredential := "test-gemini-api-key"
	created, err := service.Create(context.Background(), CreateInput{
		Name:       " Gemini primary ",
		Provider:   KindGemini,
		BaseURL:    "https://generativelanguage.googleapis.com/v1beta/",
		Credential: geminiCredential,
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if created.Name != "Gemini primary" ||
		created.Provider != KindGemini ||
		created.Status != StatusDisabled ||
		created.BaseURL != "https://generativelanguage.googleapis.com/v1beta" {
		t.Fatalf("created Gemini channel = %+v", created)
	}

	// 3. 启用渠道后，Gemini 协议解析应返回原始凭据和公开渠道配置。
	if _, err := service.SetStatus(context.Background(), created.ID, StatusActive); err != nil {
		t.Fatalf("SetStatus() error = %v", err)
	}
	resolved, err := service.ResolveForKind(context.Background(), created.ID, KindGemini)
	if err != nil ||
		resolved.Channel.ID != created.ID ||
		resolved.Channel.Provider != KindGemini ||
		resolved.Credential != geminiCredential {
		t.Fatalf("ResolveForKind(gemini) = %+v, %v", resolved, err)
	}

	// 4. OpenAI 专属操作必须在凭据进入错误适配器前拒绝 Gemini 渠道。
	if _, err := service.ResolveForKind(context.Background(), created.ID, KindOpenAI); !errors.Is(err, ErrProviderOperationUnsupported) {
		t.Fatalf("ResolveForKind(openai) error = %v", err)
	}
}

// TestServiceRejectsGeminiBeforeCredentialDecryption 验证 OpenAI 专属操作不会解密 Gemini 凭据。
func TestServiceRejectsGeminiBeforeCredentialDecryption(t *testing.T) {
	// 1. 预置一个启用的 Gemini 渠道，并使用可观察解密次数的测试保护器。
	channelID := "00112233445566778899aabbccddeeff"
	store := &memoryStore{channels: map[string]Channel{
		channelID: {
			ID:                  channelID,
			Name:                "Gemini primary",
			Provider:            KindGemini,
			BaseURL:             "https://generativelanguage.googleapis.com/v1beta",
			EncryptedCredential: "invalid-envelope-that-must-not-be-opened",
			Status:              StatusActive,
		},
	}}
	protector := &openTrackingProtector{}
	service, err := NewService(store, protector)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	// 2. 以 OpenAI 协议解析 Gemini 渠道，应得到稳定的能力不支持错误。
	if _, err := service.ResolveForKind(context.Background(), channelID, KindOpenAI); !errors.Is(err, ErrProviderOperationUnsupported) {
		t.Fatalf("ResolveForKind(openai) error = %v", err)
	}

	// 3. 协议守卫必须先于凭据解密执行。
	if protector.openCalls != 0 {
		t.Fatalf("credential Open() calls = %d, want 0", protector.openCalls)
	}
}

// TestServiceResolveSoleActiveRejectsMissingAndAmbiguousChannels 验证确定性渠道选择边界。
func TestServiceResolveSoleActiveRejectsMissingAndAmbiguousChannels(t *testing.T) {
	// Arrange：创建真实凭据保护器和空内存仓储。
	protector, err := credential.New([]byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatalf("credential.New() error = %v", err)
	}
	store := &memoryStore{channels: make(map[string]Channel)}
	service, err := NewService(store, protector)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	// Act / Assert：没有启用渠道时返回稳定错误。
	if _, err := service.ResolveSoleActive(context.Background(), KindOpenAI); !errors.Is(err, ErrNoActiveChannel) {
		t.Fatalf("empty ResolveSoleActive() error = %v", err)
	}

	// Act：创建两个启用渠道。
	for _, name := range []string{"OpenAI primary", "OpenAI secondary"} {
		_, err := service.Create(context.Background(), CreateInput{
			Name:       name,
			Provider:   KindOpenAI,
			BaseURL:    "https://api.openai.com/v1",
			Credential: "test-provider-secret-" + name,
			Status:     StatusActive,
		})
		if err != nil {
			t.Fatalf("Create(%q) error = %v", name, err)
		}
	}

	// Assert：多个候选返回歧义错误且不会任意选择。
	if _, err := service.ResolveSoleActive(context.Background(), KindOpenAI); !errors.Is(err, ErrAmbiguousActiveChannels) {
		t.Fatalf("ambiguous ResolveSoleActive() error = %v", err)
	}
}

// TestServiceRejectsInvalidCreateInput 验证渠道所有公开输入边界。
func TestServiceRejectsInvalidCreateInput(t *testing.T) {
	// Arrange：创建可执行校验流程的服务。
	protector, err := credential.New([]byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatalf("credential.New() error = %v", err)
	}
	service, err := NewService(&memoryStore{channels: make(map[string]Channel)}, protector)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	valid := CreateInput{
		Name:       "OpenAI",
		Provider:   KindOpenAI,
		BaseURL:    "https://api.openai.com/v1",
		Credential: "test-provider-secret",
	}

	// Act / Assert：每类无效输入都返回不包含凭据的校验错误。
	tests := []struct {
		// name 是当前输入边界子测试名称。
		name string
		// mutate 只修改一个待验证字段。
		mutate func(*CreateInput)
		// expectedMessage 是需要精确校验的可选公开提示。
		expectedMessage string
	}{
		{name: "empty name", mutate: func(input *CreateInput) { input.Name = " " }},
		{
			name:            "provider",
			mutate:          func(input *CreateInput) { input.Provider = "unknown" },
			expectedMessage: "provider must be openai, anthropic, or gemini",
		},
		{name: "http URL", mutate: func(input *CreateInput) { input.BaseURL = "http://api.openai.com/v1" }},
		{name: "URL empty hostname", mutate: func(input *CreateInput) { input.BaseURL = "https://:443/v1" }},
		{name: "URL user info", mutate: func(input *CreateInput) { input.BaseURL = "https://user:pass@api.openai.com/v1" }},
		{name: "URL empty query", mutate: func(input *CreateInput) { input.BaseURL = "https://api.openai.com/v1?" }},
		{name: "URL query", mutate: func(input *CreateInput) { input.BaseURL = "https://api.openai.com/v1?region=default" }},
		{name: "URL fragment", mutate: func(input *CreateInput) { input.BaseURL = "https://api.openai.com/v1#models" }},
		{name: "short credential", mutate: func(input *CreateInput) { input.Credential = "short" }},
		{name: "credential whitespace", mutate: func(input *CreateInput) { input.Credential = " test-provider-secret " }},
		{name: "status", mutate: func(input *CreateInput) { input.Status = "unknown" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := valid
			test.mutate(&input)
			_, err := service.Create(context.Background(), input)
			var validationErr *ValidationError
			if !errors.As(err, &validationErr) {
				t.Fatalf("Create() error = %v", err)
			}
			if test.expectedMessage != "" && validationErr.Message != test.expectedMessage {
				t.Fatalf("validation message = %q, want %q", validationErr.Message, test.expectedMessage)
			}
			if strings.Contains(err.Error(), input.Credential) {
				t.Fatal("validation error exposed credential")
			}
		})
	}
}
