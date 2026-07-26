package sqlstore

import (
	"context"
	"errors"
	"strings"
	"testing"

	"aster-gateway/internal/credential"
	"aster-gateway/internal/provider"
)

// TestProviderChannelPersistence 验证渠道密文持久化、列表和更新行为。
func TestProviderChannelPersistence(t *testing.T) {
	// Arrange：创建已经迁移的测试数据库。
	store := openMigratedStore(t)
	ctx := context.Background()
	channel := provider.Channel{
		ID:                  "00112233445566778899aabbccddeeff",
		Name:                "OpenAI primary",
		Provider:            provider.KindOpenAI,
		BaseURL:             "https://api.openai.com/v1",
		EncryptedCredential: "v1.encrypted-payload",
		Status:              provider.StatusDisabled,
	}

	// Act：创建并读取渠道。
	created, err := store.CreateProviderChannel(ctx, channel)
	if err != nil {
		t.Fatalf("CreateProviderChannel() error = %v", err)
	}
	listed, err := store.ListProviderChannels(ctx)

	// Assert：公开标志、密文和稳定列表均正确。
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListProviderChannels() = %+v, %v", listed, err)
	}
	if !created.CredentialConfigured || created.EncryptedCredential != channel.EncryptedCredential {
		t.Fatalf("created channel = %+v", created)
	}
	if _, err := store.CreateProviderChannel(ctx, provider.Channel{
		ID:                  "ffeeddccbbaa99887766554433221100",
		Name:                "openai PRIMARY",
		Provider:            provider.KindOpenAI,
		BaseURL:             channel.BaseURL,
		EncryptedCredential: "v1.other",
		Status:              provider.StatusDisabled,
	}); !errors.Is(err, provider.ErrNameConflict) {
		t.Fatalf("duplicate error = %v", err)
	}
	if _, err := store.CreateProviderChannel(ctx, provider.Channel{
		ID:                  "0123456789abcdef0123456789abcdef",
		Name:                "ÄSTER",
		Provider:            provider.KindOpenAI,
		BaseURL:             channel.BaseURL,
		EncryptedCredential: "v1.unicode-first",
		Status:              provider.StatusDisabled,
	}); err != nil {
		t.Fatalf("Unicode CreateProviderChannel() error = %v", err)
	}
	if _, err := store.CreateProviderChannel(ctx, provider.Channel{
		ID:                  "abcdef0123456789abcdef0123456789",
		Name:                "äster",
		Provider:            provider.KindOpenAI,
		BaseURL:             channel.BaseURL,
		EncryptedCredential: "v1.unicode-second",
		Status:              provider.StatusDisabled,
	}); !errors.Is(err, provider.ErrNameConflict) {
		t.Fatalf("Unicode duplicate error = %v", err)
	}

	// Act / Assert：状态和密文可以独立更新。
	updated, err := store.UpdateProviderChannelStatus(ctx, channel.ID, provider.StatusActive)
	if err != nil || updated.Status != provider.StatusActive {
		t.Fatalf("UpdateProviderChannelStatus() = %+v, %v", updated, err)
	}
	sole, err := store.SoleActiveProviderChannel(ctx, provider.KindOpenAI)
	if err != nil || sole.ID != channel.ID {
		t.Fatalf("SoleActiveProviderChannel() = %+v, %v", sole, err)
	}
	if _, err := store.UpdateProviderChannelStatus(
		ctx,
		"0123456789abcdef0123456789abcdef",
		provider.StatusActive,
	); err != nil {
		t.Fatalf("enable second channel: %v", err)
	}
	if _, err := store.SoleActiveProviderChannel(
		ctx,
		provider.KindOpenAI,
	); !errors.Is(err, provider.ErrAmbiguousActiveChannels) {
		t.Fatalf("ambiguous SoleActiveProviderChannel() error = %v", err)
	}
	if err := store.UpdateProviderChannelCredential(ctx, channel.ID, "v1.rotated"); err != nil {
		t.Fatalf("UpdateProviderChannelCredential() error = %v", err)
	}
	reloaded, err := store.ProviderChannelByID(ctx, channel.ID)
	if err != nil || reloaded.EncryptedCredential != "v1.rotated" {
		t.Fatalf("ProviderChannelByID() = %+v, %v", reloaded, err)
	}
}

// TestProviderChannelDatabaseDoesNotContainPlaintext 验证持久化行只包含传入密文。
func TestProviderChannelDatabaseDoesNotContainPlaintext(t *testing.T) {
	// Arrange：创建真实渠道服务并准备虚构测试凭据。
	store := openMigratedStore(t)
	ctx := context.Background()
	plaintext := "test-provider-secret"
	protector, err := credential.New([]byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatalf("credential.New() error = %v", err)
	}
	service, err := provider.NewService(store, protector)
	if err != nil {
		t.Fatalf("provider.NewService() error = %v", err)
	}

	// Act：通过领域服务创建渠道后读取数据库原始字段。
	channel, err := service.Create(ctx, provider.CreateInput{
		Name:       "Encrypted",
		Provider:   provider.KindOpenAI,
		BaseURL:    "https://api.openai.com/v1",
		Credential: plaintext,
	})
	if err != nil {
		t.Fatalf("service.Create() error = %v", err)
	}
	var stored string
	if err := store.db.QueryRowContext(
		ctx,
		"SELECT encrypted_credential FROM provider_channels WHERE id = ?",
		channel.ID,
	).Scan(&stored); err != nil {
		t.Fatalf("read stored credential: %v", err)
	}

	// Assert：数据库内容是带版本密文且不包含测试明文。
	if !strings.HasPrefix(stored, "v1.") || strings.Contains(stored, plaintext) {
		t.Fatalf("unsafe stored credential %q", stored)
	}
}
