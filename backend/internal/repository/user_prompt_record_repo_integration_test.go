//go:build integration

package repository

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestUserPromptConversations(t *testing.T) {
	ctx := context.Background()
	repo, ok := NewContentModerationRepository(integrationDB).(service.UserPromptRecordRepository)
	require.True(t, ok)
	_, err := integrationDB.ExecContext(ctx, `DELETE FROM user_prompt_records`)
	require.NoError(t, err)

	suffix := fmt.Sprint(time.Now().UnixNano())
	addUser := func(name string, deleted bool) int64 {
		var id int64
		require.NoError(t, integrationDB.QueryRowContext(ctx, `
INSERT INTO users (email, password_hash, username, deleted_at) VALUES ($1, 'x', $2, CASE WHEN $3 THEN NOW() END) RETURNING id`,
			name+suffix+"@example.com", name+suffix, deleted).Scan(&id))
		return id
	}
	alice, bob, idle, gone, goneIdle := addUser("alice", false), addUser("bob", false), addUser("idle", false), addUser("gone", true), addUser("goneidle", true)
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, `DELETE FROM user_prompt_records`)
		_, _ = integrationDB.ExecContext(ctx, `DELETE FROM users WHERE id IN ($1,$2,$3,$4,$5)`, alice, bob, idle, gone, goneIdle)
	})

	base := time.Date(2026, 12, 21, 8, 0, 0, 123456000, time.UTC)
	add := func(user int64, session, source, content, clientContext, hash string, minute int) {
		at := base.Add(time.Duration(minute) * time.Minute)
		require.NoError(t, repo.UpsertPromptRecord(ctx, &service.UserPromptRecord{
			UserID: user, UserEmail: "x@example.com", APIKeyName: fmt.Sprintf("key-%d-%s", user, suffix), SessionID: session, Source: source,
			Content: content, ClientContext: clientContext, Preview: content + clientContext, RecordDate: at.Format(time.DateOnly),
			ContentHash: fmt.Sprintf("%064s", hash), CreatedAt: at,
		}))
	}
	add(alice, "s1", "auxiliary", "", "<env>", "a0", 0)
	add(alice, "s1", "subagent", "agent task", "", "a1", 1)
	add(alice, "s1", "user", "first words", "<env>", "a2", 2)
	add(alice, "s1", "user", "first words", "<env>", "a2", 3) // 工具往返
	add(alice, "s1", "user", "second words", "", "a3", 4)
	add(bob, "s2", "auxiliary", "", "<env>", "a6", 5)
	add(bob, "s2", "subagent", "delegated", "", "a7", 6)
	add(alice, "title", "auxiliary", "Generate a title", "", "a4", 9)
	add(alice, "", "user", "no session", "", "a5", 8)
	add(bob, "s1", "user", "bob words", "", "b1", 5)
	add(gone, "s9", "user", "gone words", "", "c1", 1)

	page := pagination.PaginationParams{Page: 1, PageSize: 100}
	users, result, err := repo.ListPromptUsers(ctx, service.UserPromptUserFilter{Pagination: page, Search: suffix})
	require.NoError(t, err)
	require.EqualValues(t, 4, result.Total)
	ids := make([]int64, 0, len(users))
	for _, user := range users {
		ids = append(ids, user.UserID)
	}
	require.Equal(t, []int64{alice, bob, gone, idle}, ids, "有记录的按最近在前，没有记录的在后，已删除且无记录的不列")
	require.EqualValues(t, 3, users[0].Count)
	require.EqualValues(t, 2, users[0].AuxiliaryCount)
	require.True(t, users[2].Deleted)
	require.Nil(t, users[3].LastAt)
	users, _, err = repo.ListPromptUsers(ctx, service.UserPromptUserFilter{Pagination: page, Search: fmt.Sprint(bob)})
	require.NoError(t, err)
	require.Equal(t, bob, users[0].UserID, "ID 完全相同的排最前")
	for _, search := range []string{"BOB" + suffix, fmt.Sprintf("key-%d-%s", bob, suffix), "bob" + suffix + "@example"} {
		users, _, err = repo.ListPromptUsers(ctx, service.UserPromptUserFilter{Pagination: page, Search: search})
		require.NoError(t, err)
		require.Len(t, users, 1, search)
		require.Equal(t, bob, users[0].UserID)
	}
	users, _, err = repo.ListPromptUsers(ctx, service.UserPromptUserFilter{Pagination: page, Search: "bob" + suffix,
		UserPromptDateRange: service.UserPromptDateRange{DateFrom: "2026-12-22"}})
	require.NoError(t, err)
	require.Len(t, users, 1, "日期筛选只影响时间与条数，不影响列出用户")
	require.Zero(t, users[0].Count)

	conversations, result, err := repo.ListPromptConversations(ctx, service.UserPromptConversationFilter{Pagination: page, UserID: alice})
	require.NoError(t, err)
	require.EqualValues(t, 2, result.Total)
	require.Equal(t, []string{"s1", ""}, []string{conversations[0].SessionID, conversations[1].SessionID}, "未区分对话排最后")
	require.Equal(t, "first words<env>", conversations[0].Title)
	require.EqualValues(t, 3, conversations[0].Count)
	require.EqualValues(t, 1, conversations[0].AuxiliaryCount)
	conversations, _, err = repo.ListPromptConversations(ctx, service.UserPromptConversationFilter{Pagination: page, UserID: alice, IncludeAuxiliary: true})
	require.NoError(t, err)
	require.Len(t, conversations, 3)

	conversations, _, err = repo.ListPromptConversations(ctx, service.UserPromptConversationFilter{Pagination: page, UserID: bob})
	require.NoError(t, err)
	require.Equal(t, "delegated", conversations[0].Title, "子代理任务优先于更早的后台内容作标题")

	messages, err := repo.ListPromptMessages(ctx, service.UserPromptMessageFilter{UserID: alice, SessionID: "s1", Limit: 2})
	require.NoError(t, err)
	require.True(t, messages.HasMore)
	require.Equal(t, []string{"first words", "second words"}, []string{messages.Items[0].Content, messages.Items[1].Content}, "不混入 bob 的同名会话")
	require.Equal(t, 2, messages.Items[0].HitCount)
	require.True(t, messages.Items[0].HasContext)
	require.False(t, messages.Items[1].HasContext)
	older, err := repo.ListPromptMessages(ctx, service.UserPromptMessageFilter{UserID: alice, SessionID: "s1", Limit: 2, IncludeAuxiliary: true,
		BeforeAt: &messages.Items[0].CreatedAt, BeforeID: messages.Items[0].ID})
	require.NoError(t, err)
	require.False(t, older.HasMore)
	require.Len(t, older.Items, 2)
	require.Empty(t, older.Items[0].Content)
	require.Equal(t, "agent task", older.Items[1].Content)

	// 旧版本读取时不判断空值，直接解压；回退后详情仍要能打开。
	var emptyContent []byte
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT content FROM user_prompt_records WHERE id = $1`, older.Items[0].ID).Scan(&emptyContent))
	require.NotEmpty(t, emptyContent)

	for _, filter := range []service.UserPromptDateRange{{DateFrom: "2026-12-22"}, {DateTo: "2026-12-20"}} {
		conversations, _, err = repo.ListPromptConversations(ctx, service.UserPromptConversationFilter{Pagination: page, UserID: alice, UserPromptDateRange: filter})
		require.NoError(t, err)
		require.Empty(t, conversations)
		filtered, err := repo.ListPromptMessages(ctx, service.UserPromptMessageFilter{UserID: alice, SessionID: "s1", Limit: 10, UserPromptDateRange: filter})
		require.NoError(t, err)
		require.Empty(t, filtered.Items)
	}
	users, result, err = repo.ListPromptUsers(ctx, service.UserPromptUserFilter{Pagination: pagination.PaginationParams{Page: 2, PageSize: 3}, Search: suffix})
	require.NoError(t, err)
	require.EqualValues(t, 4, result.Total)
	require.Len(t, users, 1)
	require.Equal(t, idle, users[0].UserID)

	detail, err := repo.GetPromptRecord(ctx, messages.Items[0].ID)
	require.NoError(t, err)
	require.Equal(t, "first words", detail.Content)
	require.Equal(t, "<env>", detail.ClientContext)
	_, err = repo.GetPromptRecord(ctx, 1<<60)
	require.ErrorIs(t, err, service.ErrPromptRecordNotFound)

	// 升级前写入的行没有新列的值，仍能在未区分对话里看到。
	legacy, err := compressPromptText("legacy words")
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `
INSERT INTO user_prompt_records (user_id, record_date, content_hash, content, preview, created_at) VALUES ($1, '2026-12-21', $2, $3, 'legacy words', $4)`,
		bob, strings.Repeat("f", 64), legacy, base)
	require.NoError(t, err)
	messages, err = repo.ListPromptMessages(ctx, service.UserPromptMessageFilter{UserID: bob, Limit: 10})
	require.NoError(t, err)
	require.Len(t, messages.Items, 1)
	require.Equal(t, "legacy words", messages.Items[0].Content)
	require.Equal(t, service.UserPromptSourceUser, messages.Items[0].Source)
}
