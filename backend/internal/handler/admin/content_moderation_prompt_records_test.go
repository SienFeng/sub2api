package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type promptRecordQueryRepo struct {
	service.ContentModerationRepository
	service.UserPromptRecordRepository
	users         service.UserPromptUserFilter
	conversations service.UserPromptConversationFilter
	messages      *service.UserPromptMessageFilter
}

func (r *promptRecordQueryRepo) ListPromptUsers(_ context.Context, filter service.UserPromptUserFilter) ([]service.UserPromptUser, *pagination.PaginationResult, error) {
	r.users = filter
	return []service.UserPromptUser{}, &pagination.PaginationResult{Page: 1, PageSize: 20}, nil
}

func (r *promptRecordQueryRepo) ListPromptConversations(_ context.Context, filter service.UserPromptConversationFilter) ([]service.UserPromptConversation, *pagination.PaginationResult, error) {
	r.conversations = filter
	return []service.UserPromptConversation{}, &pagination.PaginationResult{Page: 1, PageSize: 20}, nil
}

func (r *promptRecordQueryRepo) ListPromptMessages(_ context.Context, filter service.UserPromptMessageFilter) (*service.UserPromptMessagePage, error) {
	r.messages = &filter
	return &service.UserPromptMessagePage{Items: []service.UserPromptRecord{{ID: 1, UserEmail: "someone@example.com", Content: "words"}}}, nil
}

func TestPromptRecordQueries(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &promptRecordQueryRepo{}
	svc := service.NewContentModerationService(nil, repo, nil, nil, nil, nil, nil, nil)
	t.Cleanup(svc.Stop)
	h := NewContentModerationHandler(svc)
	router := gin.New()
	router.GET("/users", h.ListPromptUsers)
	router.GET("/conversations", h.ListPromptConversations)
	router.GET("/messages", h.ListPromptMessages)
	get := func(target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		return rec
	}

	for _, target := range []string{
		"/users?date_from=21-12-2026",
		"/conversations", "/conversations?user_id=0", "/conversations?user_id=x", "/conversations?user_id=7&date_to=x",
		"/messages", "/messages?user_id=-1", "/messages?user_id=7&before_id=9", "/messages?user_id=7&before_at=2026-12-21T08:00:00Z",
		"/messages?user_id=7&before_at=yesterday&before_id=9", "/messages?user_id=7&before_at=2026-12-21T08:00:00Z&before_id=0",
	} {
		require.Equal(t, http.StatusBadRequest, get(target).Code, target)
	}
	require.Nil(t, repo.messages, "参数不合法时不查库")

	require.Equal(t, http.StatusOK, get("/users?search=+bob+&date_from=2026-12-20").Code)
	require.Equal(t, "bob", repo.users.Search)
	require.Equal(t, "2026-12-20", repo.users.DateFrom)

	require.Equal(t, http.StatusOK, get("/conversations?user_id=7").Code)
	require.EqualValues(t, 7, repo.conversations.UserID)
	require.False(t, repo.conversations.IncludeAuxiliary)
	require.Equal(t, http.StatusOK, get("/conversations?user_id=7&include_auxiliary=true").Code)
	require.True(t, repo.conversations.IncludeAuxiliary)

	// 数据库时间精确到微秒，游标丢了精度会漏掉或重复消息。
	rec := get("/messages?user_id=7&session_id=s1&include_auxiliary=true&before_at=2026-12-21T16:00:00.123456%2B08:00&before_id=9")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "s1", repo.messages.SessionID)
	require.True(t, repo.messages.IncludeAuxiliary)
	require.EqualValues(t, 9, repo.messages.BeforeID)
	require.True(t, repo.messages.BeforeAt.Equal(time.Date(2026, 12, 21, 8, 0, 0, 123456000, time.UTC)))
	require.Contains(t, rec.Body.String(), "words")
	require.NotContains(t, rec.Body.String(), "someone@example.com", "聊天记录不返回邮箱")
}
