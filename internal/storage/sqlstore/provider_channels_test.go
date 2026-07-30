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
		Priority:            100,
		Weight:              100,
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
	if !created.CredentialConfigured ||
		created.EncryptedCredential != channel.EncryptedCredential ||
		created.Priority != channel.Priority ||
		created.Weight != channel.Weight {
		t.Fatalf("created channel = %+v", created)
	}
	if _, err := store.CreateProviderChannel(ctx, provider.Channel{
		ID:                  "ffeeddccbbaa99887766554433221100",
		Name:                "openai PRIMARY",
		Provider:            provider.KindOpenAI,
		BaseURL:             channel.BaseURL,
		EncryptedCredential: "v1.other",
		Status:              provider.StatusDisabled,
		Priority:            100,
		Weight:              100,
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
		Priority:            100,
		Weight:              100,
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
		Priority:            100,
		Weight:              100,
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

// TestProviderChannelRoutingPersistence 验证候选过滤、稳定排序和原子路由更新。
func TestProviderChannelRoutingPersistence(t *testing.T) {
	// 1. 创建不同服务商、状态和优先级的渠道集合。
	store := openMigratedStore(t)
	ctx := context.Background()
	channels := []provider.Channel{
		{
			ID:                  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Name:                "OpenAI secondary",
			Provider:            provider.KindOpenAI,
			BaseURL:             "https://api.openai.com/v1",
			EncryptedCredential: "v1.openai-secondary",
			Status:              provider.StatusActive,
			Priority:            10,
			Weight:              200,
		},
		{
			ID:                  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			Name:                "OpenAI primary",
			Provider:            provider.KindOpenAI,
			BaseURL:             "https://api.openai.com/v1",
			EncryptedCredential: "v1.openai-primary",
			Status:              provider.StatusActive,
			Priority:            10,
			Weight:              100,
		},
		{
			ID:                  "cccccccccccccccccccccccccccccccc",
			Name:                "OpenAI disabled",
			Provider:            provider.KindOpenAI,
			BaseURL:             "https://api.openai.com/v1",
			EncryptedCredential: "v1.openai-disabled",
			Status:              provider.StatusDisabled,
			Priority:            0,
			Weight:              1000,
		},
		{
			ID:                  "dddddddddddddddddddddddddddddddd",
			Name:                "Anthropic primary",
			Provider:            provider.KindAnthropic,
			BaseURL:             "https://api.anthropic.com/v1",
			EncryptedCredential: "v1.anthropic-primary",
			Status:              provider.StatusActive,
			Priority:            0,
			Weight:              1000,
		},
	}
	for _, channel := range channels {
		if _, err := store.CreateProviderChannel(ctx, channel); err != nil {
			t.Fatalf("CreateProviderChannel(%s) error = %v", channel.ID, err)
		}
	}

	// 2. OpenAI 候选必须排除其他服务商和禁用渠道，并按优先级与 ID 排序。
	candidates, err := store.ListActiveRouteCandidates(ctx, provider.KindOpenAI)
	if err != nil {
		t.Fatalf("ListActiveRouteCandidates() error = %v", err)
	}
	if len(candidates) != 2 ||
		candidates[0].ID != channels[0].ID ||
		candidates[1].ID != channels[1].ID ||
		candidates[0].Provider != provider.KindOpenAI ||
		candidates[0].Priority != 10 ||
		candidates[0].Weight != 200 {
		t.Fatalf("route candidates = %+v", candidates)
	}

	// 3. 更新完整路由配置后，其他字段和认证密文必须保持不变。
	if _, err := store.db.ExecContext(
		ctx,
		"UPDATE provider_channels SET updated_at = ? WHERE id = ?",
		"2000-01-01 00:00:00",
		channels[0].ID,
	); err != nil {
		t.Fatalf("set old updated_at: %v", err)
	}
	updated, err := store.UpdateProviderChannelRouting(ctx, channels[0].ID, 5, 500)
	if err != nil {
		t.Fatalf("UpdateProviderChannelRouting() error = %v", err)
	}
	if updated.Priority != 5 ||
		updated.Weight != 500 ||
		updated.Status != channels[0].Status ||
		updated.Name != channels[0].Name ||
		updated.UpdatedAt.Year() == 2000 ||
		updated.EncryptedCredential != channels[0].EncryptedCredential {
		t.Fatalf("updated channel = %+v", updated)
	}
	candidates, err = store.ListActiveRouteCandidates(ctx, provider.KindOpenAI)
	if err != nil || len(candidates) != 2 || candidates[0].ID != channels[0].ID {
		t.Fatalf("updated candidates = %+v, %v", candidates, err)
	}

	// 4. 不存在渠道使用稳定领域错误。
	if _, err := store.UpdateProviderChannelRouting(
		ctx,
		"eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
		5,
		500,
	); !errors.Is(err, provider.ErrChannelNotFound) {
		t.Fatalf("missing UpdateProviderChannelRouting() error = %v", err)
	}
}

// TestProviderChannelRoutingConstraints 验证数据库拒绝越界值和非整数数值。
func TestProviderChannelRoutingConstraints(t *testing.T) {
	// 1. 创建一个可用于原始约束更新的合法渠道。
	store := openMigratedStore(t)
	ctx := context.Background()
	channel := provider.Channel{
		ID:                  "00112233445566778899aabbccddeeff",
		Name:                "Constrained",
		Provider:            provider.KindOpenAI,
		BaseURL:             "https://api.openai.com/v1",
		EncryptedCredential: "v1.constrained",
		Status:              provider.StatusActive,
		Priority:            100,
		Weight:              100,
	}
	if _, err := store.CreateProviderChannel(ctx, channel); err != nil {
		t.Fatalf("CreateProviderChannel() error = %v", err)
	}

	// 2. 原子更新中任一字段非法时，两个字段都不得改变。
	if _, err := store.UpdateProviderChannelRouting(ctx, channel.ID, 5, 0); err == nil {
		t.Fatal("UpdateProviderChannelRouting() error = nil")
	}
	reloaded, err := store.ProviderChannelByID(ctx, channel.ID)
	if err != nil || reloaded.Priority != 100 || reloaded.Weight != 100 {
		t.Fatalf("channel after rejected atomic update = %+v, %v", reloaded, err)
	}

	// 3. CHECK 约束必须拒绝范围外值和 SQLite REAL 值。
	for _, statement := range []struct {
		// column 是本次直接更新的路由列。
		column string
		// value 是应被数据库约束拒绝的绑定值。
		value any
	}{
		{column: "priority", value: -1},
		{column: "priority", value: 1001},
		{column: "priority", value: 1.5},
		{column: "weight", value: 0},
		{column: "weight", value: 1001},
		{column: "weight", value: 1.5},
	} {
		query := "UPDATE provider_channels SET " + statement.column + " = ? WHERE id = ?"
		if _, err := store.db.ExecContext(ctx, query, statement.value, channel.ID); err == nil {
			t.Fatalf("%s value %v was accepted", statement.column, statement.value)
		}
	}

	// 4. 所有失败更新都必须保持原始合法配置。
	reloaded, err = store.ProviderChannelByID(ctx, channel.ID)
	if err != nil || reloaded.Priority != 100 || reloaded.Weight != 100 {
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
