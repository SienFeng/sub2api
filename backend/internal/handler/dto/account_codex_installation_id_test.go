package dto

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAccountListItemCarriesCodexInstallationID(t *testing.T) {
	const deviceID = "5d2c1f0e-8a3b-4c6d-9e7f-102132435465"
	account := &service.Account{
		ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Extra: map[string]any{"openai_device_id": deviceID},
	}
	full := AccountFromServiceShallow(account)
	require.Equal(t, deviceID, full.CodexInstallationID)
	require.Equal(t, deviceID, AccountListItemFromAccount(full).CodexInstallationID)

	account.Extra = nil
	require.Empty(t, AccountFromServiceShallow(account).CodexInstallationID)
}
