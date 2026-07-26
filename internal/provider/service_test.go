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
		name   string
		mutate func(*CreateInput)
	}{
		{name: "empty name", mutate: func(input *CreateInput) { input.Name = " " }},
		{name: "provider", mutate: func(input *CreateInput) { input.Provider = "unknown" }},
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
			if strings.Contains(err.Error(), input.Credential) {
				t.Fatal("validation error exposed credential")
			}
		})
	}
}
