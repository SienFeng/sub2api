package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type promptRecordHandlerTestRepo struct {
	contentModerationHandlerTestRepo
	recordMu sync.Mutex
	contents []string
}

func (r *promptRecordHandlerTestRepo) UpsertPromptRecord(_ context.Context, record *service.UserPromptRecord) error {
	r.recordMu.Lock()
	defer r.recordMu.Unlock()
	r.contents = append(r.contents, record.Content)
	return nil
}

func (r *promptRecordHandlerTestRepo) ListPromptUsers(context.Context, service.UserPromptUserFilter) ([]service.UserPromptUser, *pagination.PaginationResult, error) {
	return nil, nil, nil
}

func (r *promptRecordHandlerTestRepo) ListPromptConversations(context.Context, service.UserPromptConversationFilter) ([]service.UserPromptConversation, *pagination.PaginationResult, error) {
	return nil, nil, nil
}

func (r *promptRecordHandlerTestRepo) ListPromptMessages(context.Context, service.UserPromptMessageFilter) (*service.UserPromptMessagePage, error) {
	return nil, nil
}

func (r *promptRecordHandlerTestRepo) GetPromptRecord(context.Context, int64) (*service.UserPromptRecord, error) {
	return nil, service.ErrPromptRecordNotFound
}

func (r *promptRecordHandlerTestRepo) CleanupExpiredPromptRecords(context.Context, time.Time) (int64, error) {
	return 0, nil
}

func (r *promptRecordHandlerTestRepo) DeleteAllPromptRecords(context.Context) (int64, error) {
	return 0, nil
}

func (r *promptRecordHandlerTestRepo) GetLogPrompt(context.Context, int64) (*service.ContentModerationLogPrompt, error) {
	return nil, service.ErrPromptRecordNotFound
}

// 被关键词拦截的请求同样要留下输入记录，否则无法复核蓄意触发的用户。
func TestRunSecurityAuditRecordsPromptEvenWhenBlocked(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &promptRecordHandlerTestRepo{}
	svc := service.NewContentModerationService(&contentModerationHandlerSettingRepo{values: map[string]string{
		service.SettingKeyRiskControlEnabled:      "true",
		service.SettingKeyContentModerationConfig: `{"enabled":true,"mode":"pre_block","sample_rate":100,"all_groups":true,"blocked_keywords":["forbidden"],"keyword_blocking_mode":"keyword_only","prompt_record_enabled":true}`,
	}}, repo, nil, nil, nil, nil, nil, nil)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	decision := runSecurityAudit(c, nil, nil, svc, nil, middleware2.AuthSubject{UserID: 7},
		service.ContentModerationProtocolOpenAIResponses, "gpt-test", []byte(`{"input":"a forbidden request"}`), "http")
	svc.Stop()

	require.NotNil(t, decision)
	require.False(t, decision.AllowNextStage)
	require.Equal(t, []string{"a forbidden request"}, repo.contents)
}
