package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/gin-gonic/gin"
)

const (
	defaultPromptRecordRetentionDays = 7

	promptRecordQueueSize       = 4096
	promptRecordMaxPendingBytes = 64 << 20
	promptRecordWorkers         = 2
	promptRecordWriteTimeout    = 10 * time.Second
	promptRecordPreviewRunes    = 240
	promptRecordMessageRunes    = 4000
	maxPromptRecordMessages     = 30

	// 保留期以天为单位，按小时清理可让到期记录最多延迟约一小时被删除。
	promptRecordCleanupInterval = time.Hour
)

var ErrPromptRecordNotFound = infraerrors.NotFound("PROMPT_RECORD_NOT_FOUND", "提示词记录不存在或已过期")

// UserPromptRecord 是一条去重后的输入：同一对话、同一轮、同一内容只留一条。
type UserPromptRecord struct {
	ID     int64 `json:"id"`
	UserID int64 `json:"user_id"`
	// UserEmail 只用于搜索，不返回给界面。
	UserEmail  string `json:"-"`
	APIKeyID   int64  `json:"api_key_id"`
	APIKeyName string `json:"api_key_name"`
	GroupName  string `json:"group_name"`
	Endpoint   string `json:"endpoint"`
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	// RequestID 是最近一次出现时的请求 ID。
	RequestID string `json:"request_id"`
	// SessionID 由客户端自报，空表示未区分对话；查询时必须同时限定 UserID。
	SessionID string `json:"session_id"`
	// Source 取 UserPromptSource*。
	Source string `json:"source"`
	// RecordDate 为服务器时区的 YYYY-MM-DD。
	RecordDate  string `json:"record_date"`
	ContentHash string `json:"-"`
	// Content 是用户说的话；聊天记录接口只返回开头一段，并置 ContentClipped。
	Content        string `json:"content"`
	ContentClipped bool   `json:"content_clipped"`
	// ClientContext 是客户端自动附带的内容，仅详情接口返回；HasContext 表示有没有。
	ClientContext string `json:"client_context,omitempty"`
	HasContext    bool   `json:"has_context"`
	// ContentBytes 是用户的话与附带内容的合计大小。
	ContentBytes int       `json:"content_bytes"`
	Truncated    bool      `json:"truncated"`
	Preview      string    `json:"preview"`
	HitCount     int       `json:"hit_count"`
	CreatedAt    time.Time `json:"created_at"`
	LastSeenAt   time.Time `json:"last_seen_at"`
}

// UserPromptDateRange 按服务器时区的日期筛选，含首尾两天；空表示不限。
type UserPromptDateRange struct {
	DateFrom string
	DateTo   string
}

type UserPromptUserFilter struct {
	UserPromptDateRange
	Pagination pagination.PaginationParams
	Search     string // 用户 ID、用户名、邮箱或 API Key 名称
}

// UserPromptUser 是用户列的一行。没有记录的用户 LastAt 为空。
type UserPromptUser struct {
	UserID   int64      `json:"user_id"`
	Username string     `json:"username"`
	Deleted  bool       `json:"deleted"`
	LastAt   *time.Time `json:"last_at"`
	Count    int64      `json:"count"`
	// AuxiliaryCount 是默认不显示的后台请求条数，让管理员知道还有内容被收起。
	AuxiliaryCount int64 `json:"auxiliary_count"`
}

type UserPromptConversationFilter struct {
	UserPromptDateRange
	Pagination pagination.PaginationParams
	UserID     int64
	// IncludeAuxiliary 为 false 时不列出只含客户端后台请求的对话。
	IncludeAuxiliary bool
}

// UserPromptConversation 是对话列的一行。SessionID 为空表示未区分对话。
type UserPromptConversation struct {
	SessionID string    `json:"session_id"`
	Title     string    `json:"title"`
	LastAt    time.Time `json:"last_at"`
	// Count 是用户与子代理的条数，AuxiliaryCount 是客户端后台请求的条数。
	Count          int64 `json:"count"`
	AuxiliaryCount int64 `json:"auxiliary_count"`
}

type UserPromptMessageFilter struct {
	UserPromptDateRange
	UserID    int64
	SessionID string
	// IncludeAuxiliary 为 false 时不返回客户端后台请求。
	IncludeAuxiliary bool
	// BeforeAt 与 BeforeID 是已加载的最早一条，用于向前翻页。
	BeforeAt *time.Time
	BeforeID int64
	Limit    int
}

// UserPromptMessagePage 按时间正序返回一页聊天记录。
type UserPromptMessagePage struct {
	Items   []UserPromptRecord `json:"items"`
	HasMore bool               `json:"has_more"`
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
	ListPromptUsers(ctx context.Context, filter UserPromptUserFilter) ([]UserPromptUser, *pagination.PaginationResult, error)
	ListPromptConversations(ctx context.Context, filter UserPromptConversationFilter) ([]UserPromptConversation, *pagination.PaginationResult, error)
	ListPromptMessages(ctx context.Context, filter UserPromptMessageFilter) (*UserPromptMessagePage, error)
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

func (record *UserPromptRecord) pendingSize() int64 {
	return int64(len(record.Content) + len(record.ClientContext))
}

// enqueue 不阻塞请求：条数或待写字节超限时丢弃并计数。
func (r *userPromptRecorder) enqueue(record *UserPromptRecord) {
	size := record.pendingSize()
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
	defer r.pendingBytes.Add(-record.pendingSize())
	record.Preview = promptRecordPreview(record.Content)
	if record.Preview == "" {
		// 只有客户端附带内容的行也给出摘要，折叠时能看出里面是什么。
		record.Preview = promptRecordPreview(record.ClientContext)
	}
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
func (s *ContentModerationService) RecordUserPrompt(c *gin.Context, input ContentModerationCheckInput) {
	if s == nil || s.promptRecorder == nil || c == nil || c.Request == nil || input.UserID <= 0 || len(input.Body) == 0 {
		return
	}
	// embeddings 是批量向量化数据而非对话提示词，记录它只会淹没有效内容。
	if input.Protocol == "openai_embeddings" {
		return
	}
	snapshot, err := s.loadRuntimeSnapshot(c.Request.Context())
	if err != nil || !snapshot.riskControlEnabled || !snapshot.config.PromptRecordEnabled {
		return
	}
	prompt := ExtractLatestUserPrompt(input.Body)
	if prompt.Text.Text == "" && prompt.Context.Text == "" {
		return
	}
	origin := resolveUserPromptOrigin(c, input.Protocol, input.Body)
	if prompt.TurnID != "" {
		origin.TurnID = prompt.TurnID
	}
	hashed := prompt.Text.Text
	if hashed == "" {
		// 只有客户端附带的内容，用户没有说话。
		hashed = prompt.Context.Text
		if origin.Source == UserPromptSourceUser {
			origin.Source = UserPromptSourceAuxiliary
		}
	}
	now := timezone.Now()
	s.promptRecorder.enqueue(&UserPromptRecord{
		UserID: input.UserID, UserEmail: input.UserEmail,
		APIKeyID: input.APIKeyID, APIKeyName: input.APIKeyName, GroupName: input.GroupName,
		Endpoint: input.Endpoint, Provider: input.Provider, Model: input.Model, RequestID: input.RequestID,
		SessionID: origin.SessionID, Source: origin.Source,
		RecordDate: now.Format(time.DateOnly), ContentHash: promptRecordHash(origin, hashed),
		// 提取出的文本是整段 input 的子串；不复制的话，排队的一句短话会让几兆请求体留在内存里，且不计入队列上限。
		Content: strings.Clone(prompt.Text.Text), ClientContext: strings.Clone(prompt.Context.Text),
		ContentBytes: len(prompt.Text.Text) + len(prompt.Context.Text),
		Truncated:    prompt.Text.Truncated || prompt.Context.Truncated,
		CreatedAt:    now,
	})
}

// promptRecordHash 决定哪些输入算同一条：对话、线程、轮次、来源和内容都相同才合并。各段带长度，避免拼接后串位。
// 没有轮次编号的客户端，同一对话当天说两次相同的话会合成一条。
func promptRecordHash(origin userPromptOrigin, content string) string {
	hash := sha256.New()
	for _, part := range [...]string{origin.SessionID, origin.ThreadID, origin.TurnID, origin.Source, content} {
		_, _ = fmt.Fprintf(hash, "%d:", len(part))
		_, _ = io.WriteString(hash, part)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// promptRecordPreview 生成列表摘要：单行、脱敏、限长，并剔除 PostgreSQL TEXT 不接受的字符。
func promptRecordPreview(content string) string {
	head := strings.ReplaceAll(strings.ToValidUTF8(trimRunes(content, promptRecordPreviewRunes*8), ""), "\x00", "")
	return trimRunes(redactContentModerationSecrets(normalizeContentModerationText(head)), promptRecordPreviewRunes)
}

func (s *ContentModerationService) ListPromptUsers(ctx context.Context, filter UserPromptUserFilter) ([]UserPromptUser, *pagination.PaginationResult, error) {
	if s.promptRecorder == nil {
		return nil, nil, errPromptRecordUnavailable()
	}
	filter.Pagination = normalizePromptRecordPagination(filter.Pagination)
	return s.promptRecorder.repo.ListPromptUsers(ctx, filter)
}

func (s *ContentModerationService) ListPromptConversations(ctx context.Context, filter UserPromptConversationFilter) ([]UserPromptConversation, *pagination.PaginationResult, error) {
	if s.promptRecorder == nil {
		return nil, nil, errPromptRecordUnavailable()
	}
	filter.Pagination = normalizePromptRecordPagination(filter.Pagination)
	return s.promptRecorder.repo.ListPromptConversations(ctx, filter)
}

// ListPromptMessages 返回某个用户某个对话的一页聊天记录；正文过长时只返回开头，完整内容走详情接口。
func (s *ContentModerationService) ListPromptMessages(ctx context.Context, filter UserPromptMessageFilter) (*UserPromptMessagePage, error) {
	if s.promptRecorder == nil {
		return nil, errPromptRecordUnavailable()
	}
	if filter.Limit <= 0 || filter.Limit > maxPromptRecordMessages {
		filter.Limit = maxPromptRecordMessages
	}
	page, err := s.promptRecorder.repo.ListPromptMessages(ctx, filter)
	if err != nil {
		return nil, err
	}
	for i := range page.Items {
		content := page.Items[i].Content
		page.Items[i].Content = trimRunes(content, promptRecordMessageRunes)
		page.Items[i].ContentClipped = len(page.Items[i].Content) < len(content)
	}
	return page, nil
}

func errPromptRecordUnavailable() error {
	return infraerrors.ServiceUnavailable("PROMPT_RECORD_UNAVAILABLE", "提示词记录不可用")
}

func normalizePromptRecordPagination(params pagination.PaginationParams) pagination.PaginationParams {
	if params.Page <= 0 {
		params.Page = 1
	}
	if params.PageSize <= 0 {
		params.PageSize = 20
	}
	if params.PageSize > 100 {
		params.PageSize = 100
	}
	return params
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
