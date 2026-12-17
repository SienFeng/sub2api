package repository

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

const promptRecordCleanupBatch = 5000

// 服务层通过类型断言取得该能力；签名不一致时必须在编译期暴露，否则功能会静默关闭。
var _ service.UserPromptRecordRepository = (*contentModerationRepository)(nil)

// UpsertPromptRecord 写入当天首次出现的输入；同一用户当天重复发送时只累加次数。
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
	content, err := compressPromptText(record.Content)
	if err != nil {
		return fmt.Errorf("compress user prompt record: %w", err)
	}
	_, err = r.db.ExecContext(ctx, `
INSERT INTO user_prompt_records (
    user_id, user_email, api_key_id, api_key_name, group_name, endpoint, provider, model, request_id,
    record_date, content_hash, content, content_bytes, truncated, preview, created_at, last_seen_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::date, $11, $12, $13, $14, $15, $16, $16)
ON CONFLICT (user_id, record_date, content_hash) DO UPDATE
SET hit_count = user_prompt_records.hit_count + 1,
    last_seen_at = GREATEST(user_prompt_records.last_seen_at, EXCLUDED.last_seen_at),
    request_id = EXCLUDED.request_id
`, record.UserID, record.UserEmail, record.APIKeyID, record.APIKeyName, record.GroupName, record.Endpoint,
		record.Provider, record.Model, record.RequestID, record.RecordDate, record.ContentHash, content,
		record.ContentBytes, record.Truncated, record.Preview, record.CreatedAt)
	if err != nil {
		return fmt.Errorf("insert user prompt record: %w", err)
	}
	return nil
}

const promptRecordColumns = `id, user_id, user_email, api_key_id, api_key_name, group_name, endpoint, provider, model,
    request_id, record_date::text, content_bytes, truncated, preview, hit_count, created_at, last_seen_at`

func promptRecordScanTargets(record *service.UserPromptRecord) []any {
	return []any{
		&record.ID, &record.UserID, &record.UserEmail, &record.APIKeyID, &record.APIKeyName, &record.GroupName,
		&record.Endpoint, &record.Provider, &record.Model, &record.RequestID, &record.RecordDate,
		&record.ContentBytes, &record.Truncated, &record.Preview, &record.HitCount, &record.CreatedAt, &record.LastSeenAt,
	}
}

func (r *contentModerationRepository) ListPromptRecords(ctx context.Context, filter service.UserPromptRecordFilter) ([]service.UserPromptRecord, *pagination.PaginationResult, error) {
	where := []string{"TRUE"}
	var args []any
	add := func(expr string, value any) {
		args = append(args, value)
		where = append(where, strings.ReplaceAll(expr, "?", "$"+strconv.Itoa(len(args))))
	}
	if filter.Search != "" {
		// 纯数字按用户 ID 精确匹配，避免与邮箱中的数字混淆。
		if userID, err := strconv.ParseInt(filter.Search, 10, 64); err == nil {
			add("user_id = ?", userID)
		} else {
			add("(user_email ILIKE ? OR api_key_name ILIKE ?)", "%"+escapeLikePattern(filter.Search)+"%")
		}
	}
	if filter.DateFrom != "" {
		add("record_date >= ?::date", filter.DateFrom)
	}
	if filter.DateTo != "" {
		add("record_date <= ?::date", filter.DateTo)
	}
	whereSQL := " WHERE " + strings.Join(where, " AND ")

	var total int64
	if err := r.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM user_prompt_records"+whereSQL, args...).Scan(&total); err != nil {
		return nil, nil, fmt.Errorf("count user prompt records: %w", err)
	}
	args = append(args, filter.Pagination.Limit(), filter.Pagination.Offset())
	rows, err := r.db.QueryContext(ctx, "SELECT "+promptRecordColumns+" FROM user_prompt_records"+whereSQL+
		fmt.Sprintf(" ORDER BY last_seen_at DESC, id DESC LIMIT $%d OFFSET $%d", len(args)-1, len(args)), args...)
	if err != nil {
		return nil, nil, fmt.Errorf("list user prompt records: %w", err)
	}
	defer func() { _ = rows.Close() }()
	items := make([]service.UserPromptRecord, 0)
	for rows.Next() {
		var item service.UserPromptRecord
		if err := rows.Scan(promptRecordScanTargets(&item)...); err != nil {
			return nil, nil, fmt.Errorf("scan user prompt record: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate user prompt records: %w", err)
	}
	return items, paginationResultFromTotal(total, filter.Pagination), nil
}

func (r *contentModerationRepository) GetPromptRecord(ctx context.Context, id int64) (*service.UserPromptRecord, error) {
	var record service.UserPromptRecord
	var content []byte
	err := r.db.QueryRowContext(ctx, "SELECT "+promptRecordColumns+", content FROM user_prompt_records WHERE id = $1", id).
		Scan(append(promptRecordScanTargets(&record), &content)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrPromptRecordNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get user prompt record: %w", err)
	}
	if record.Content, err = decompressPromptText(content); err != nil {
		return nil, fmt.Errorf("decompress user prompt record: %w", err)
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
