package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
)

const (
	defaultPromptRecordRetentionDays = 7

	promptRecordQueueSize       = 4096
	promptRecordMaxPendingBytes = 64 << 20
	promptRecordWorkers         = 2
	promptRecordWriteTimeout    = 10 * time.Second
	promptRecordPreviewRunes    = 240

	// 保留期以天为单位，按小时清理可让到期记录最多延迟约一小时被删除。
	promptRecordCleanupInterval = time.Hour
)

var ErrPromptRecordNotFound = infraerrors.NotFound("PROMPT_RECORD_NOT_FOUND", "提示词记录不存在或已过期")

// UserPromptRecord 是用户某天的一条去重后的输入。Content 仅在详情接口返回。
type UserPromptRecord struct {
	ID         int64  `json:"id"`
	UserID     int64  `json:"user_id"`
	UserEmail  string `json:"user_email"`
	APIKeyID   int64  `json:"api_key_id"`
	APIKeyName string `json:"api_key_name"`
	GroupName  string `json:"group_name"`
	Endpoint   string `json:"endpoint"`
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	// RequestID 是最近一次出现时的请求 ID。
	RequestID string `json:"request_id"`
	// RecordDate 为服务器时区的 YYYY-MM-DD。
	RecordDate   string    `json:"record_date"`
	ContentHash  string    `json:"-"`
	Content      string    `json:"content,omitempty"`
	ContentBytes int       `json:"content_bytes"`
	Truncated    bool      `json:"truncated"`
	Preview      string    `json:"preview"`
	HitCount     int       `json:"hit_count"`
	CreatedAt    time.Time `json:"created_at"`
	LastSeenAt   time.Time `json:"last_seen_at"`
}

type UserPromptRecordFilter struct {
	Pagination pagination.PaginationParams
	Search     string // 用户 ID、邮箱或 API Key 名称
	DateFrom   string
	DateTo     string
}

// UserPromptRecordStatus 是本实例的记录器运行状态，重启后计数清零。
type UserPromptRecordStatus struct {
	Written            int64      `json:"written"`
	Dropped            int64      `json:"dropped"`
	Errors             int64      `json:"errors"`
	LastCleanupAt      *time.Time `json:"last_cleanup_at,omitempty"`
	LastCleanupDeleted int64      `json:"last_cleanup_deleted"`
}

type ContentModerationLogPrompt struct {
	Content   string `json:"content"`
	Truncated bool   `json:"truncated"`
}

// UserPromptRecordRepository 由内容审计仓储实现。
type UserPromptRecordRepository interface {
	UpsertPromptRecord(ctx context.Context, record *UserPromptRecord) error
	ListPromptRecords(ctx context.Context, filter UserPromptRecordFilter) ([]UserPromptRecord, *pagination.PaginationResult, error)
	GetPromptRecord(ctx context.Context, id int64) (*UserPromptRecord, error)
	CleanupExpiredPromptRecords(ctx context.Context, before time.Time) (int64, error)
	DeleteAllPromptRecords(ctx context.Context) (int64, error)
	GetLogPrompt(ctx context.Context, logID int64) (*ContentModerationLogPrompt, error)
}

// UserPromptRecordClearResult 是一键删除全部用户输入记录的结果。
type UserPromptRecordClearResult struct {
	Deleted int64 `json:"deleted"`
}

type userPromptRecorder struct {
	repo               UserPromptRecordRepository
	queue              chan *UserPromptRecord
	pendingBytes       atomic.Int64
	written            atomic.Int64
	dropped            atomic.Int64
	errors             atomic.Int64
	lastCleanupUnix    atomic.Int64
	lastCleanupDeleted atomic.Int64
}

func newUserPromptRecorder(repo ContentModerationRepository) *userPromptRecorder {
	promptRepo, ok := repo.(UserPromptRecordRepository)
	if !ok {
		return nil
	}
	return &userPromptRecorder{repo: promptRepo, queue: make(chan *UserPromptRecord, promptRecordQueueSize)}
}

func (r *userPromptRecorder) status() UserPromptRecordStatus {
	if r == nil {
		return UserPromptRecordStatus{}
	}
	status := UserPromptRecordStatus{
		Written: r.written.Load(), Dropped: r.dropped.Load(), Errors: r.errors.Load(),
		LastCleanupDeleted: r.lastCleanupDeleted.Load(),
	}
	if unix := r.lastCleanupUnix.Load(); unix > 0 {
		at := time.Unix(unix, 0)
		status.LastCleanupAt = &at
	}
	return status
}

// enqueue 不阻塞请求：条数或待写字节超限时丢弃并计数。
func (r *userPromptRecorder) enqueue(record *UserPromptRecord) {
	size := int64(len(record.Content))
	if r.pendingBytes.Add(size) > promptRecordMaxPendingBytes {
		r.pendingBytes.Add(-size)
		r.dropped.Add(1)
		return
	}
	select {
	case r.queue <- record:
	default:
		r.pendingBytes.Add(-size)
		r.dropped.Add(1)
	}
}

func (r *userPromptRecorder) write(record *UserPromptRecord) {
	defer r.pendingBytes.Add(-int64(len(record.Content)))
	record.Preview = promptRecordPreview(record.Content)
	ctx, cancel := context.WithTimeout(context.Background(), promptRecordWriteTimeout)
	defer cancel()
	if err := r.repo.UpsertPromptRecord(ctx, record); err != nil {
		r.errors.Add(1)
		slog.Warn("user_prompt_record.write_failed", "user_id", record.UserID, "error", err)
		return
	}
	r.written.Add(1)
}

func (s *ContentModerationService) startPromptRecorder() {
	if s.promptRecorder == nil {
		return
	}
	s.workers.Add(promptRecordWorkers + 1)
	for i := 0; i < promptRecordWorkers; i++ {
		go func() {
			defer s.workers.Done()
			s.promptRecordWorker()
		}()
	}
	go func() {
		defer s.workers.Done()
		s.promptRecordCleanupWorker()
	}()
}

func (s *ContentModerationService) promptRecordWorker() {
	for {
		select {
		case record := <-s.promptRecorder.queue:
			s.promptRecorder.write(record)
		case <-s.stopCh:
			for {
				select {
				case record := <-s.promptRecorder.queue:
					s.promptRecorder.write(record)
				default:
					return
				}
			}
		}
	}
}

func (s *ContentModerationService) promptRecordCleanupWorker() {
	timer := time.NewTimer(contentModerationCleanupDelay)
	defer timer.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-timer.C:
		}
		s.runPromptRecordCleanupOnce()
		timer.Reset(promptRecordCleanupInterval)
	}
}

// runPromptRecordCleanupOnce 每次都重新读取保留天数，后台修改后下一轮即生效；
// 记录开关关闭后仍会清理已有记录。
func (s *ContentModerationService) runPromptRecordCleanupOnce() {
	ctx, cancel := context.WithTimeout(context.Background(), contentModerationCleanupTimeout)
	defer cancel()
	cfg, err := s.loadConfig(ctx)
	if err != nil {
		slog.Warn("user_prompt_record.cleanup_load_config_failed", "error", err)
		return
	}
	now := time.Now()
	deleted, err := s.promptRecorder.repo.CleanupExpiredPromptRecords(ctx, now.AddDate(0, 0, -cfg.PromptRecordRetentionDays))
	if err != nil {
		slog.Warn("user_prompt_record.cleanup_failed", "deleted", deleted, "error", err)
		return
	}
	s.promptRecorder.lastCleanupUnix.Store(now.Unix())
	s.promptRecorder.lastCleanupDeleted.Store(deleted)
	slog.Info("user_prompt_record.cleanup_done", "retention_days", cfg.PromptRecordRetentionDays, "deleted", deleted)
}

// RecordUserPrompt 在开关打开时异步记录用户的最新输入。仅受风控总开关与
// PromptRecordEnabled 控制，不受内容审计的启用状态、分组、模型或采样范围影响。
func (s *ContentModerationService) RecordUserPrompt(ctx context.Context, input ContentModerationCheckInput) {
	if s == nil || s.promptRecorder == nil || input.UserID <= 0 || len(input.Body) == 0 {
		return
	}
	// embeddings 是批量向量化数据而非对话提示词，记录它只会淹没有效内容。
	if input.Protocol == "openai_embeddings" {
		return
	}
	snapshot, err := s.loadRuntimeSnapshot(ctx)
	if err != nil || !snapshot.riskControlEnabled || !snapshot.config.PromptRecordEnabled {
		return
	}
	prompt := ExtractLatestUserPromptText(input.Body)
	if prompt.Text == "" {
		return
	}
	now := timezone.Now()
	sum := sha256.Sum256([]byte(prompt.Text))
	s.promptRecorder.enqueue(&UserPromptRecord{
		UserID: input.UserID, UserEmail: input.UserEmail,
		APIKeyID: input.APIKeyID, APIKeyName: input.APIKeyName, GroupName: input.GroupName,
		Endpoint: input.Endpoint, Provider: input.Provider, Model: input.Model, RequestID: input.RequestID,
		RecordDate: now.Format(time.DateOnly), ContentHash: hex.EncodeToString(sum[:]),
		Content: prompt.Text, ContentBytes: len(prompt.Text), Truncated: prompt.Truncated,
		CreatedAt: now,
	})
}

// promptRecordPreview 生成列表摘要：单行、脱敏、限长，并剔除 PostgreSQL TEXT 不接受的字符。
func promptRecordPreview(content string) string {
	head := strings.ReplaceAll(strings.ToValidUTF8(trimRunes(content, promptRecordPreviewRunes*8), ""), "\x00", "")
	return trimRunes(redactContentModerationSecrets(normalizeContentModerationText(head)), promptRecordPreviewRunes)
}

func (s *ContentModerationService) ListPromptRecords(ctx context.Context, filter UserPromptRecordFilter) ([]UserPromptRecord, *pagination.PaginationResult, error) {
	if s.promptRecorder == nil {
		return nil, nil, infraerrors.ServiceUnavailable("PROMPT_RECORD_UNAVAILABLE", "提示词记录不可用")
	}
	if filter.Pagination.Page <= 0 {
		filter.Pagination.Page = 1
	}
	if filter.Pagination.PageSize <= 0 {
		filter.Pagination.PageSize = 20
	}
	if filter.Pagination.PageSize > 100 {
		filter.Pagination.PageSize = 100
	}
	return s.promptRecorder.repo.ListPromptRecords(ctx, filter)
}

func (s *ContentModerationService) GetPromptRecord(ctx context.Context, id int64) (*UserPromptRecord, error) {
	if s.promptRecorder == nil {
		return nil, ErrPromptRecordNotFound
	}
	return s.promptRecorder.repo.GetPromptRecord(ctx, id)
}

// ClearPromptRecords 删除当前已保存的全部用户输入记录，不受列表筛选影响。记录是异步写入的，
// 删除时还在写入队列里的输入稍后仍会出现；记录开关保持原样。
func (s *ContentModerationService) ClearPromptRecords(ctx context.Context) (*UserPromptRecordClearResult, error) {
	if s.promptRecorder == nil {
		return nil, infraerrors.ServiceUnavailable("PROMPT_RECORD_UNAVAILABLE", "提示词记录不可用")
	}
	deleted, err := s.promptRecorder.repo.DeleteAllPromptRecords(ctx)
	if err != nil {
		slog.Warn("user_prompt_record.clear_failed", "deleted", deleted, "error", err)
		return nil, fmt.Errorf("clear user prompt records: %w", err)
	}
	slog.Info("user_prompt_record.cleared", "deleted", deleted)
	return &UserPromptRecordClearResult{Deleted: deleted}, nil
}

func (s *ContentModerationService) GetLogPrompt(ctx context.Context, logID int64) (*ContentModerationLogPrompt, error) {
	if s.promptRecorder == nil {
		return nil, ErrPromptRecordNotFound
	}
	return s.promptRecorder.repo.GetLogPrompt(ctx, logID)
}
