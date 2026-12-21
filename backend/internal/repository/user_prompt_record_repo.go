package repository

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

const promptRecordCleanupBatch = 5000

// 服务层通过类型断言取得该能力；签名不一致时必须在编译期暴露，否则功能会静默关闭。
var _ service.UserPromptRecordRepository = (*contentModerationRepository)(nil)

// UpsertPromptRecord 写入当天首次出现的输入；哈希相同（同一对话、同一轮、同一内容）时只累加次数。
// 先 UPDATE 再 INSERT，使工具往返产生的大量重复无需压缩和传输正文。
func (r *contentModerationRepository) UpsertPromptRecord(ctx context.Context, record *service.UserPromptRecord) error {
	updated, err := r.db.ExecContext(ctx, `
UPDATE user_prompt_records
SET hit_count = hit_count + 1, last_seen_at = GREATEST(last_seen_at, $4), request_id = $5
WHERE user_id = $1 AND record_date = $2::date AND content_hash = $3
`, record.UserID, record.RecordDate, record.ContentHash, record.CreatedAt, record.RequestID)
	if err != nil {
		return fmt.Errorf("touch user prompt record: %w", err)
	}
	if affected, err := updated.RowsAffected(); err != nil {
		return fmt.Errorf("touch user prompt record: %w", err)
	} else if affected > 0 {
		return nil
	}
	// content 列非空，且旧版本读取时必须能解压，所以没有用户的话时也写压缩后的空文本。
	content, err := gzipPromptText(record.Content)
	if err != nil {
		return fmt.Errorf("compress user prompt record: %w", err)
	}
	clientContext, err := compressPromptText(record.ClientContext)
	if err != nil {
		return fmt.Errorf("compress user prompt context: %w", err)
	}
	_, err = r.db.ExecContext(ctx, `
INSERT INTO user_prompt_records (
    user_id, user_email, api_key_id, api_key_name, group_name, endpoint, provider, model, request_id,
    record_date, content_hash, content, content_bytes, truncated, preview, created_at, last_seen_at,
    session_id, source, client_context
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::date, $11, $12, $13, $14, $15, $16, $16, $17, $18, $19)
ON CONFLICT (user_id, record_date, content_hash) DO UPDATE
SET hit_count = user_prompt_records.hit_count + 1,
    last_seen_at = GREATEST(user_prompt_records.last_seen_at, EXCLUDED.last_seen_at),
    request_id = EXCLUDED.request_id
`, record.UserID, record.UserEmail, record.APIKeyID, record.APIKeyName, record.GroupName, record.Endpoint,
		record.Provider, record.Model, record.RequestID, record.RecordDate, record.ContentHash, content,
		record.ContentBytes, record.Truncated, record.Preview, record.CreatedAt,
		record.SessionID, record.Source, clientContext)
	if err != nil {
		return fmt.Errorf("insert user prompt record: %w", err)
	}
	return nil
}

const promptRecordColumns = `id, user_id, api_key_id, api_key_name, group_name, endpoint, provider, model,
    request_id, session_id, source, record_date::text, content_bytes, truncated, preview, hit_count, created_at, last_seen_at,
    client_context IS NOT NULL, content`

// scanPromptRecord 扫描 promptRecordColumns；extra 接在其后。
func scanPromptRecord(scan func(...any) error, record *service.UserPromptRecord, extra ...any) error {
	var content []byte
	if err := scan(append([]any{
		&record.ID, &record.UserID, &record.APIKeyID, &record.APIKeyName, &record.GroupName,
		&record.Endpoint, &record.Provider, &record.Model, &record.RequestID, &record.SessionID, &record.Source,
		&record.RecordDate, &record.ContentBytes, &record.Truncated, &record.Preview, &record.HitCount,
		&record.CreatedAt, &record.LastSeenAt, &record.HasContext, &content,
	}, extra...)...); err != nil {
		return err
	}
	text, err := decompressPromptText(content)
	if err != nil {
		return fmt.Errorf("decompress user prompt record: %w", err)
	}
	record.Content = text
	return nil
}

// promptRecordWhere 累积条件，并把 ? 依次换成位置参数。
type promptRecordWhere struct {
	clauses []string
	args    []any
}

func (w *promptRecordWhere) arg(value any) string {
	w.args = append(w.args, value)
	return "$" + strconv.Itoa(len(w.args))
}

func (w *promptRecordWhere) add(expr string, values ...any) {
	for _, value := range values {
		expr = strings.Replace(expr, "?", w.arg(value), 1)
	}
	w.clauses = append(w.clauses, expr)
}

func (w *promptRecordWhere) addDates(dates service.UserPromptDateRange) {
	if dates.DateFrom != "" {
		w.add("record_date >= ?::date", dates.DateFrom)
	}
	if dates.DateTo != "" {
		w.add("record_date <= ?::date", dates.DateTo)
	}
}

func (w *promptRecordWhere) sql() string {
	if len(w.clauses) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(w.clauses, " AND ")
}

// ListPromptUsers 以用户表为主列出全部用户，并补上已删除但仍有记录的用户。最近时间与条数只看用户自己说的话，
// 没有时退回到其它来源，使仅有后台请求的用户也能找到。
func (r *contentModerationRepository) ListPromptUsers(ctx context.Context, filter service.UserPromptUserFilter) ([]service.UserPromptUser, *pagination.PaginationResult, error) {
	var where promptRecordWhere
	where.addDates(filter.UserPromptDateRange)
	base := `
WITH stats AS (
    SELECT user_id,
           COALESCE(MAX(created_at) FILTER (WHERE source = 'user'), MAX(created_at)) AS last_at,
           COUNT(*) FILTER (WHERE source = 'user') AS prompt_count,
           COUNT(*) FILTER (WHERE source = 'auxiliary') AS auxiliary_count
    FROM user_prompt_records` + where.sql() + `
    GROUP BY user_id
), listed AS (
    SELECT COALESCE(u.id, s.user_id) AS user_id, COALESCE(u.username, '') AS username, COALESCE(u.email, '') AS email,
           (u.id IS NULL OR u.deleted_at IS NOT NULL) AS deleted, s.last_at, COALESCE(s.prompt_count, 0) AS prompt_count,
           COALESCE(s.auxiliary_count, 0) AS auxiliary_count
    FROM users u FULL JOIN stats s ON s.user_id = u.id
    WHERE u.deleted_at IS NULL OR s.user_id IS NOT NULL
)`
	where.clauses = nil
	order := "last_at DESC NULLS LAST, user_id"
	if filter.Search != "" {
		like := "%" + escapeLikePattern(filter.Search) + "%"
		byKey := "EXISTS (SELECT 1 FROM user_prompt_records k WHERE k.user_id = listed.user_id AND k.api_key_name ILIKE ?)"
		if userID, err := strconv.ParseInt(filter.Search, 10, 64); err == nil {
			// 纯数字不匹配邮箱：QQ 邮箱之类会带出一批无关用户。
			where.add("(user_id = ? OR username ILIKE ? OR "+byKey+")", userID, like, like)
			// 用户名和 Key 里也可能有这串数字，ID 完全相同的排最前。
			order = fmt.Sprintf("(user_id = %d) DESC, ", userID) + order
		} else {
			where.add("(username ILIKE ? OR email ILIKE ? OR "+byKey+")", like, like, like)
		}
	}
	var total int64
	if err := r.db.QueryRowContext(ctx, base+" SELECT COUNT(*) FROM listed"+where.sql(), where.args...).Scan(&total); err != nil {
		return nil, nil, fmt.Errorf("count user prompt users: %w", err)
	}
	query := base + " SELECT user_id, username, deleted, last_at, prompt_count, auxiliary_count FROM listed" + where.sql() +
		" ORDER BY " + order + " LIMIT " + where.arg(filter.Pagination.Limit()) + " OFFSET " + where.arg(filter.Pagination.Offset())
	rows, err := r.db.QueryContext(ctx, query, where.args...)
	if err != nil {
		return nil, nil, fmt.Errorf("list user prompt users: %w", err)
	}
	defer func() { _ = rows.Close() }()
	items := make([]service.UserPromptUser, 0)
	for rows.Next() {
		var item service.UserPromptUser
		if err := rows.Scan(&item.UserID, &item.Username, &item.Deleted, &item.LastAt, &item.Count, &item.AuxiliaryCount); err != nil {
			return nil, nil, fmt.Errorf("scan user prompt user: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate user prompt users: %w", err)
	}
	return items, paginationResultFromTotal(total, filter.Pagination), nil
}

// ListPromptConversations 按会话 ID 汇总某个用户的对话，未区分对话排在最后。标题取最早一句用户的话。
func (r *contentModerationRepository) ListPromptConversations(ctx context.Context, filter service.UserPromptConversationFilter) ([]service.UserPromptConversation, *pagination.PaginationResult, error) {
	var where promptRecordWhere
	where.add("user_id = ?", filter.UserID)
	where.addDates(filter.UserPromptDateRange)
	having := ""
	if !filter.IncludeAuxiliary {
		having = " HAVING COUNT(*) FILTER (WHERE source <> 'auxiliary') > 0"
	}
	var total int64
	if err := r.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT session_id FROM user_prompt_records"+where.sql()+
		" GROUP BY session_id"+having+") conversations", where.args...).Scan(&total); err != nil {
		return nil, nil, fmt.Errorf("count user prompt conversations: %w", err)
	}
	query := `
SELECT session_id,
       COALESCE((ARRAY_AGG(preview ORDER BY CASE source WHEN 'user' THEN 0 WHEN 'subagent' THEN 1 ELSE 2 END, created_at, id) FILTER (WHERE preview <> ''))[1], ''),
       COALESCE(MAX(created_at) FILTER (WHERE source <> 'auxiliary'), MAX(created_at)) AS last_at,
       COUNT(*) FILTER (WHERE source <> 'auxiliary'),
       COUNT(*) FILTER (WHERE source = 'auxiliary')
FROM user_prompt_records` + where.sql() + " GROUP BY session_id" + having +
		" ORDER BY (session_id = ''), last_at DESC, session_id LIMIT " + where.arg(filter.Pagination.Limit()) + " OFFSET " + where.arg(filter.Pagination.Offset())
	rows, err := r.db.QueryContext(ctx, query, where.args...)
	if err != nil {
		return nil, nil, fmt.Errorf("list user prompt conversations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	items := make([]service.UserPromptConversation, 0)
	for rows.Next() {
		var item service.UserPromptConversation
		if err := rows.Scan(&item.SessionID, &item.Title, &item.LastAt, &item.Count, &item.AuxiliaryCount); err != nil {
			return nil, nil, fmt.Errorf("scan user prompt conversation: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate user prompt conversations: %w", err)
	}
	return items, paginationResultFromTotal(total, filter.Pagination), nil
}

// ListPromptMessages 从最新往前取一页，再按时间正序返回。用 (created_at, id) 作游标，翻页期间有新输入也不会重复或漏掉。
func (r *contentModerationRepository) ListPromptMessages(ctx context.Context, filter service.UserPromptMessageFilter) (*service.UserPromptMessagePage, error) {
	var where promptRecordWhere
	where.add("user_id = ?", filter.UserID)
	where.add("session_id = ?", filter.SessionID)
	where.addDates(filter.UserPromptDateRange)
	if !filter.IncludeAuxiliary {
		where.add("source <> 'auxiliary'")
	}
	if filter.BeforeAt != nil {
		where.add("(created_at, id) < (?::timestamptz, ?::bigint)", *filter.BeforeAt, filter.BeforeID)
	}
	rows, err := r.db.QueryContext(ctx, "SELECT "+promptRecordColumns+" FROM user_prompt_records"+where.sql()+
		" ORDER BY created_at DESC, id DESC LIMIT "+where.arg(filter.Limit+1), where.args...)
	if err != nil {
		return nil, fmt.Errorf("list user prompt messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	page := &service.UserPromptMessagePage{Items: make([]service.UserPromptRecord, 0, filter.Limit)}
	for rows.Next() {
		if len(page.Items) == filter.Limit {
			page.HasMore = true
			break
		}
		var item service.UserPromptRecord
		if err := scanPromptRecord(rows.Scan, &item); err != nil {
			return nil, fmt.Errorf("scan user prompt message: %w", err)
		}
		page.Items = append(page.Items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate user prompt messages: %w", err)
	}
	slices.Reverse(page.Items)
	return page, nil
}

func (r *contentModerationRepository) GetPromptRecord(ctx context.Context, id int64) (*service.UserPromptRecord, error) {
	var record service.UserPromptRecord
	var clientContext []byte
	err := scanPromptRecord(r.db.QueryRowContext(ctx, "SELECT "+promptRecordColumns+", client_context FROM user_prompt_records WHERE id = $1", id).Scan,
		&record, &clientContext)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrPromptRecordNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get user prompt record: %w", err)
	}
	if record.ClientContext, err = decompressPromptText(clientContext); err != nil {
		return nil, fmt.Errorf("decompress user prompt context: %w", err)
	}
	return &record, nil
}

// CleanupExpiredPromptRecords 分批删除，避免首次缩短保留期时长时间持锁。
func (r *contentModerationRepository) CleanupExpiredPromptRecords(ctx context.Context, before time.Time) (int64, error) {
	var total int64
	for {
		result, err := r.db.ExecContext(ctx, `
DELETE FROM user_prompt_records
WHERE id IN (SELECT id FROM user_prompt_records WHERE last_seen_at < $1 ORDER BY last_seen_at LIMIT $2)
`, before, promptRecordCleanupBatch)
		if err != nil {
			return total, fmt.Errorf("delete expired user prompt records: %w", err)
		}
		deleted, err := result.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("delete expired user prompt records: %w", err)
		}
		total += deleted
		if deleted < promptRecordCleanupBatch {
			return total, nil
		}
	}
}

// DeleteAllPromptRecords 删除调用时已有的全部记录：先取当时最大的 id，再按 id 分批删除，避免长时间持锁；
// 之后才写进来的记录不受影响，循环也不会被持续写入拖住。
func (r *contentModerationRepository) DeleteAllPromptRecords(ctx context.Context) (int64, error) {
	var maxID sql.NullInt64
	if err := r.db.QueryRowContext(ctx, `SELECT MAX(id) FROM user_prompt_records`).Scan(&maxID); err != nil {
		return 0, fmt.Errorf("find latest user prompt record: %w", err)
	}
	if !maxID.Valid {
		return 0, nil
	}
	var total int64
	for {
		result, err := r.db.ExecContext(ctx, `
DELETE FROM user_prompt_records
WHERE id IN (SELECT id FROM user_prompt_records WHERE id <= $1 ORDER BY id LIMIT $2)
`, maxID.Int64, promptRecordCleanupBatch)
		if err != nil {
			return total, fmt.Errorf("delete all user prompt records: %w", err)
		}
		deleted, err := result.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("delete all user prompt records: %w", err)
		}
		total += deleted
		if deleted < promptRecordCleanupBatch {
			return total, nil
		}
	}
}

func (r *contentModerationRepository) GetLogPrompt(ctx context.Context, logID int64) (*service.ContentModerationLogPrompt, error) {
	var evidence []byte
	var result service.ContentModerationLogPrompt
	err := r.db.QueryRowContext(ctx, `
SELECT prompt_evidence, prompt_evidence_truncated FROM content_moderation_logs
WHERE id = $1 AND prompt_evidence IS NOT NULL`, logID).Scan(&evidence, &result.Truncated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrPromptRecordNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get content moderation prompt evidence: %w", err)
	}
	if result.Content, err = decompressPromptText(evidence); err != nil {
		return nil, fmt.Errorf("decompress content moderation prompt evidence: %w", err)
	}
	return &result, nil
}

// compressPromptText 返回 any：空文本必须写入 SQL NULL，而不是空 BYTEA。
func compressPromptText(text string) (any, error) {
	if text == "" {
		return nil, nil
	}
	return gzipPromptText(text)
}

func gzipPromptText(text string) ([]byte, error) {
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	if _, err := io.WriteString(writer, text); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decompressPromptText(data []byte) (string, error) {
	if len(data) == 0 {
		return "", nil
	}
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	defer func() { _ = reader.Close() }()
	text, err := io.ReadAll(reader)
	if err != nil {
		return "", err
	}
	return string(text), nil
}
