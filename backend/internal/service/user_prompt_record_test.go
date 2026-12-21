package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestExtractLatestUserPrompt(t *testing.T) {
	tests := []struct{ name, body, want string }{
		{"chat keeps formatting", `{"messages":[{"role":"user","content":"old"},{"role":"assistant","content":"ok"},{"role":"user","content":"line1\n  line2"}]}`, "line1\n  line2"},
		{"adjacent user messages are merged", `{"messages":[{"role":"assistant","content":"ok"},{"role":"user","content":"part1"},{"role":"user","content":"part2"}]}`, "part1\n\npart2"},
		{"anthropic tool loop walks back to the prompt", `{"messages":[{"role":"user","content":[{"type":"text","text":"do it"}]},{"role":"assistant","content":[{"type":"tool_use","name":"ls","input":{}}]},{"role":"user","content":[{"type":"tool_result","content":"file list"}]}]}`, "do it"},
		{"reminder blocks are split out", `{"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>hidden</system-reminder>"},{"type":"text","text":"hi"}]}]}`, "hi"},
		{"trailing assistant prefill does not hide the prompt", `{"messages":[{"role":"user","content":"bad"},{"role":"assistant","content":"{"}]}`, "bad"},
		{"responses string", `{"input":"hello"}`, "hello"},
		{"responses tool loop", `{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"fix"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]},{"type":"function_call","name":"sh","arguments":"{}"},{"type":"function_call_output","output":"done"}]}`, "fix\n[image]"},
		{"responses tool output only", `{"previous_response_id":"r","input":[{"type":"function_call_output","output":"done"}]}`, ""},
		{"responses string items", `{"input":["a","b"]}`, "a\n\nb"},
		{"websocket nested input", `{"type":"response.create","response":{"input":"ws"}}`, "ws"},
		{"gemini", `{"contents":[{"role":"model","parts":[{"text":"x"}]},{"role":"user","parts":[{"text":"g1"},{"inlineData":{"data":"AAAA"}}]}]}`, "g1\n[file]"},
		{"decoy field cannot hide the real one", `{"messages":[{"role":"user","content":"decoy"}],"input":"real"}`, "decoy\n\nreal"},
		{"image prompt", `{"model":"gpt-image","prompt":"a cat"}`, "a cat"},
		{"codex websocket prewarm has no user text", `{"type":"response.create","model":"gpt","instructions":"You are Codex","input":[],"generate":false,"tools":[{"name":"sh","description":"run"}],"client_metadata":{"a":"b"}}`, ""},
		{"empty conversation cannot hide the prompt field", `{"messages":[],"prompt":"a cat"}`, "a cat"},
		{"empty conversation next to a real one", `{"messages":[],"input":"real"}`, "real"},
		{"unknown protocol keeps client text", `{"model":"m","questions":{"q":{"type":"text","text":"why"}},"data":"AAAA"}`, "why"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ExtractLatestUserPrompt([]byte(tt.body))
			require.Equal(t, tt.want, got.Text.Text)
			require.False(t, got.Text.Truncated)
		})
	}
}

func TestExtractFullPromptTextKeepsWholeConversation(t *testing.T) {
	got := ExtractFullPromptText([]byte(`{"instructions":"be nice","input":[{"role":"user","content":[{"type":"input_text","text":"q1"}]},{"role":"assistant","content":[{"type":"output_text","text":"a1"}]},{"type":"function_call","name":"shell","arguments":"{\"cmd\":\"ls\"}"},{"type":"function_call_output","output":"secret.txt"}]}`))
	require.False(t, got.Truncated)
	require.Equal(t, "[system]\nbe nice\n\n[user]\nq1\n\n[assistant]\na1\n\n[function_call]\nshell\n{\"cmd\":\"ls\"}\n\n[function_call_output]\nsecret.txt", got.Text)

	toolOnly := ExtractFullPromptText([]byte(`{"previous_response_id":"r","input":[{"type":"function_call_output","output":"done"}]}`))
	require.Equal(t, "[function_call_output]\ndone", toolOnly.Text, "只有工具结果的触发请求也必须留证")

	anthropic := ExtractFullPromptText([]byte(`{"system":[{"type":"text","text":"sys"}],"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"bash","input":{"cmd":"id"}}]},{"role":"user","content":[{"type":"tool_result","content":[{"type":"text","text":"root"}]}]}]}`))
	require.Equal(t, "[system]\nsys\n\n[assistant]\nbash\n{\"cmd\":\"id\"}\n\n[user]\nroot", anthropic.Text)
}

func TestPromptTextTruncationIsMarkedAndValidUTF8(t *testing.T) {
	long := strings.Repeat("中", maxPromptTextBytes/3+100)
	latest := ExtractLatestUserPrompt([]byte(`{"input":"` + long + `"}`)).Text
	require.True(t, latest.Truncated)
	require.LessOrEqual(t, len(latest.Text), maxPromptTextBytes)
	require.True(t, utf8.ValidString(latest.Text))

	full := ExtractFullPromptText([]byte(`{"messages":[{"role":"user","content":"` + long + `"},{"role":"user","content":"trigger"}]}`))
	require.True(t, full.Truncated)
	require.True(t, strings.HasSuffix(full.Text, "[user]\ntrigger"), "截断时优先保留靠近触发点的内容")
	require.LessOrEqual(t, len(full.Text), maxPromptTextBytes)
	require.True(t, utf8.ValidString(full.Text))
}

type promptRecordTestRepo struct {
	contentModerationTestRepo
	recordMu      sync.Mutex
	records       []UserPromptRecord
	cleanupBefore time.Time
	upsertErr     error
	deleteAllErr  error
}

func (r *promptRecordTestRepo) UpsertPromptRecord(_ context.Context, record *UserPromptRecord) error {
	r.recordMu.Lock()
	defer r.recordMu.Unlock()
	r.records = append(r.records, *record)
	return r.upsertErr
}

func (r *promptRecordTestRepo) ListPromptUsers(context.Context, UserPromptUserFilter) ([]UserPromptUser, *pagination.PaginationResult, error) {
	return nil, nil, nil
}

func (r *promptRecordTestRepo) ListPromptConversations(context.Context, UserPromptConversationFilter) ([]UserPromptConversation, *pagination.PaginationResult, error) {
	return nil, nil, nil
}

func (r *promptRecordTestRepo) ListPromptMessages(context.Context, UserPromptMessageFilter) (*UserPromptMessagePage, error) {
	return &UserPromptMessagePage{Items: append([]UserPromptRecord(nil), r.records...)}, nil
}

func (r *promptRecordTestRepo) GetPromptRecord(context.Context, int64) (*UserPromptRecord, error) {
	return nil, ErrPromptRecordNotFound
}

func (r *promptRecordTestRepo) CleanupExpiredPromptRecords(_ context.Context, before time.Time) (int64, error) {
	r.cleanupBefore = before
	return 3, nil
}

func (r *promptRecordTestRepo) DeleteAllPromptRecords(context.Context) (int64, error) {
	r.recordMu.Lock()
	defer r.recordMu.Unlock()
	if r.deleteAllErr != nil {
		return 0, r.deleteAllErr
	}
	deleted := int64(len(r.records))
	r.records = nil
	return deleted, nil
}

func (r *promptRecordTestRepo) GetLogPrompt(context.Context, int64) (*ContentModerationLogPrompt, error) {
	return nil, ErrPromptRecordNotFound
}

func promptRecordInput(protocol, body string) ContentModerationCheckInput {
	return ContentModerationCheckInput{UserID: 7, UserEmail: "u@example.com", Protocol: protocol, Body: []byte(body)}
}

func promptRecordContext(headers map[string]string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	for name, value := range headers {
		c.Request.Header.Set(name, value)
	}
	return c
}

func TestRecordUserPromptScope(t *testing.T) {
	tests := []struct {
		name, risk, config, protocol string
		want                         int
	}{
		// 内容审计关闭、分组与模型均不匹配时仍须记录。
		{"independent from audit scope", "true", `{"enabled":false,"mode":"off","all_groups":false,"sample_rate":0,"model_filter":{"type":"include","models":["other"]},"prompt_record_enabled":true}`, ContentModerationProtocolOpenAIResponses, 1},
		{"off by default", "true", `{"enabled":true}`, ContentModerationProtocolOpenAIResponses, 0},
		{"risk control off", "false", `{"prompt_record_enabled":true}`, ContentModerationProtocolOpenAIResponses, 0},
		{"embeddings skipped", "true", `{"prompt_record_enabled":true}`, "openai_embeddings", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &promptRecordTestRepo{}
			svc := NewContentModerationService(&contentModerationTestSettingRepo{values: map[string]string{
				SettingKeyRiskControlEnabled: tt.risk, SettingKeyContentModerationConfig: tt.config,
			}}, repo, nil, nil, nil, nil, nil, nil)
			svc.RecordUserPrompt(promptRecordContext(nil), promptRecordInput(tt.protocol, `{"input":"hello\nworld"}`))
			svc.Stop() // Stop 必须写完已入队的记录
			require.Len(t, repo.records, tt.want)
			if tt.want > 0 {
				require.Equal(t, "hello\nworld", repo.records[0].Content)
				require.Equal(t, "hello world", repo.records[0].Preview)
				require.Len(t, repo.records[0].ContentHash, 64)
				require.Zero(t, svc.promptRecorder.pendingBytes.Load())
				require.EqualValues(t, 1, svc.promptRecorder.status().Written)
			}
		})
	}
}

func TestPromptRecorderDropsInsteadOfBlocking(t *testing.T) {
	recorder := newUserPromptRecorder(&promptRecordTestRepo{upsertErr: errors.New("db down")})
	for i := 0; i < promptRecordQueueSize+5; i++ {
		recorder.enqueue(&UserPromptRecord{Content: "x"})
	}
	require.EqualValues(t, 5, recorder.status().Dropped)
	require.EqualValues(t, promptRecordQueueSize, recorder.pendingBytes.Load())
	recorder.write(<-recorder.queue)
	require.EqualValues(t, 1, recorder.status().Errors)
	require.EqualValues(t, promptRecordQueueSize-1, recorder.pendingBytes.Load())
}

func TestPromptRecordRetentionConfig(t *testing.T) {
	settings := &contentModerationTestSettingRepo{values: map[string]string{SettingKeyContentModerationConfig: `{}`}}
	repo := &promptRecordTestRepo{}
	svc := NewContentModerationService(settings, repo, nil, nil, nil, nil, nil, nil)
	t.Cleanup(svc.Stop)

	view, err := svc.GetConfig(context.Background())
	require.NoError(t, err)
	require.False(t, view.PromptRecordEnabled)
	require.False(t, view.KeywordBanEnabled)
	require.False(t, view.AuditAPIBanEnabled)
	require.Equal(t, defaultPromptRecordRetentionDays, view.PromptRecordRetentionDays)

	enabled, days := true, 30
	view, err = svc.UpdateConfig(context.Background(), UpdateContentModerationConfigInput{
		PromptRecordEnabled: &enabled, PromptRecordRetentionDays: &days, KeywordBanEnabled: &enabled, AuditAPIBanEnabled: &enabled,
	})
	require.NoError(t, err)
	require.True(t, view.PromptRecordEnabled && view.KeywordBanEnabled && view.AuditAPIBanEnabled)
	require.Equal(t, 30, view.PromptRecordRetentionDays)

	svc.runPromptRecordCleanupOnce()
	require.WithinDuration(t, time.Now().AddDate(0, 0, -30), repo.cleanupBefore, time.Minute)
	require.EqualValues(t, 3, svc.promptRecorder.status().LastCleanupDeleted)

	for _, invalid := range []int{0, -1, maxContentModerationRetentionDays + 1} {
		_, err = svc.UpdateConfig(context.Background(), UpdateContentModerationConfigInput{PromptRecordRetentionDays: &invalid})
		require.Error(t, err, "越界天数必须报错，不能静默改写")
	}
}

// 一键删除不跟列表筛选走，删掉库里全部记录；记录器不可用或删除失败时如实报错。
func TestClearPromptRecordsDeletesEverything(t *testing.T) {
	settings := &contentModerationTestSettingRepo{values: map[string]string{SettingKeyContentModerationConfig: `{}`}}
	repo := &promptRecordTestRepo{records: []UserPromptRecord{{ID: 1, UserID: 7}, {ID: 2, UserID: 8}}}
	svc := NewContentModerationService(settings, repo, nil, nil, nil, nil, nil, nil)
	t.Cleanup(svc.Stop)

	result, err := svc.ClearPromptRecords(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 2, result.Deleted)
	require.Empty(t, repo.records)

	repo.deleteAllErr = errors.New("database unavailable")
	result, err = svc.ClearPromptRecords(context.Background())
	require.Nil(t, result)
	require.ErrorContains(t, err, "database unavailable")

	unavailable := NewContentModerationService(settings, &contentModerationTestRepo{}, nil, nil, nil, nil, nil, nil)
	t.Cleanup(unavailable.Stop)
	_, err = unavailable.ClearPromptRecords(context.Background())
	require.True(t, infraerrors.IsServiceUnavailable(err), "记录器不可用时不能假装删除成功: %v", err)
}

func TestRecordCyberPolicyEventKeepsPromptEvidence(t *testing.T) {
	repo := &contentModerationTestRepo{}
	svc := NewContentModerationService(&contentModerationTestSettingRepo{values: map[string]string{
		SettingKeyRiskControlEnabled: "true", SettingKeyContentModerationConfig: `{}`,
	}}, repo, nil, nil, nil, nil, nil, nil)
	t.Cleanup(svc.Stop)
	svc.RecordCyberPolicyEvent(context.Background(), CyberPolicyRecordInput{UserID: 1, Prompt: PromptText{Text: "[user]\nattack", Truncated: true}})
	logs := repo.snapshotLogs()
	require.Len(t, logs, 1)
	require.Equal(t, PromptText{Text: "[user]\nattack", Truncated: true}, logs[0].PromptEvidence)
}
