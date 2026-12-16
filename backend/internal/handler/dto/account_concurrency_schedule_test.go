package dto

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAccountListItemCarriesConcurrencyScheduleState(t *testing.T) {
	account := &service.Account{ID: 1, Concurrency: 2}
	require.Nil(t, AccountListItemFromAccount(AccountFromServiceShallow(account)).ConcurrencySchedule)

	account.Extra = map[string]any{
		service.AccountConcurrencyScheduleExtraKey: map[string]any{
			"enabled": true, "rules": []any{}, "fallback": map[string]any{"concurrency": 1},
		},
	}
	item := AccountListItemFromAccount(AccountFromServiceShallow(account))
	require.NotNil(t, item.ConcurrencySchedule)
	require.False(t, item.ConcurrencySchedule.Closed)
	require.Equal(t, 1, item.ConcurrencySchedule.EffectiveConcurrency)
	require.Equal(t, 2, item.Concurrency, "基础并发保持配置值")
}
