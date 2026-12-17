package repository

import (
	"context"
	"database/sql/driver"
	"regexp"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestContentModerationRepositoryEngineMetaInsert(t *testing.T) {
	for _, meta := range []*service.ContentModerationEngineMeta{nil, {Engine: "typesafe", Model: "jev-fixed", RulesVersion: "rules-v1", SkippedImages: 1}} {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		args := make([]driver.Value, 28)
		for i := range args {
			args[i] = sqlmock.AnyArg()
		}
		if meta == nil {
			args[25] = nil
		} else {
			args[25] = `{"engine":"typesafe","model":"jev-fixed","rules_version":"rules-v1","skipped_images":1}`
		}
		mock.ExpectQuery("INSERT INTO content_moderation_logs").WithArgs(args...).WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow(1, time.Now()))
		err = NewContentModerationRepository(db).CreateLog(context.Background(), &service.ContentModerationLog{EngineMeta: meta})
		require.NoError(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
		mock.ExpectClose()
		require.NoError(t, db.Close())
	}
}

func TestContentModerationRepositoryEngineMetaRead(t *testing.T) {
	for _, meta := range []any{nil, `{"engine":"typesafe","model":"jev-fixed","rules_version":"rules-v1","skipped_images":1}`} {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		mock.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		columns := []string{"id", "request_id", "user_id", "user_email", "api_key_id", "api_key_name", "group_id", "group_name", "endpoint", "provider", "model", "mode", "action", "flagged", "highest_category", "highest_score", "category_scores", "threshold_snapshot", "input_excerpt", "upstream_latency_ms", "error", "violation_count", "auto_banned", "email_sent", "status", "queue_delay_ms", "matched_keyword", "created_at", "engine_meta", "has_prompt_evidence"}
		mock.ExpectQuery("SELECT[\\s\\S]*l.engine_meta").WillReturnRows(sqlmock.NewRows(columns).AddRow(1, "req", nil, "", nil, "", nil, "", "/v1/responses", "business", "gpt-model", "observe", "allow", false, "sexual", 0.1, `{"sexual":0.1}`, `{"sexual":0.8}`, "sample", 10, "", 0, false, false, "active", nil, "", time.Now(), meta, true))
		logs, _, err := NewContentModerationRepository(db).ListLogs(context.Background(), service.ContentModerationLogFilter{})
		require.NoError(t, err)
		require.Len(t, logs, 1)
		require.Equal(t, "gpt-model", logs[0].Model)
		require.True(t, logs[0].HasPromptEvidence)
		if meta == nil {
			require.Nil(t, logs[0].EngineMeta)
		} else {
			require.Equal(t, "jev-fixed", logs[0].EngineMeta.Model)
			require.Equal(t, 1, logs[0].EngineMeta.SkippedImages)
		}
		require.NoError(t, mock.ExpectationsWereMet())
		mock.ExpectClose()
		require.NoError(t, db.Close())
	}
}

func TestBuildContentModerationLogWhere_BlockedIncludesAllBlockActions(t *testing.T) {
	where, args := buildContentModerationLogWhere(service.ContentModerationLogFilter{Result: "blocked"})

	require.Empty(t, args)
	sql := strings.Join(where, " AND ")
	require.Contains(t, sql, "l.action IN ('block', 'keyword_block', 'hash_block')")
	require.NotContains(t, sql, "l.action = 'block'")
}

func TestBuildContentModerationLogWhere_ErrorExcludesImageSafetyEvidence(t *testing.T) {
	where, args := buildContentModerationLogWhere(service.ContentModerationLogFilter{Result: "error"})

	require.Empty(t, args)
	sql := strings.Join(where, " AND ")
	require.Contains(t, sql, "l.error <> ''")
	require.Contains(t, sql, "l.action <> '"+service.ContentModerationActionImageSafety+"'")
}

func TestContentModerationRepositoryCountFlaggedByUserSince_ExcludesCyberLogOnly(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	repo := NewContentModerationRepository(db)
	since := time.Now().Add(-time.Hour)
	mock.ExpectQuery(regexp.QuoteMeta("AND mode <> 'cyber_log_only'\n  AND mode <> 'risk_control_log_only'")).
		WithArgs(int64(12), since, true, false, false).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	count, err := repo.CountFlaggedByUserSince(context.Background(), 12, since, service.ContentModerationBanScope{CyberPolicy: true})
	require.NoError(t, err)
	require.Zero(t, count)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestContentModerationRepositoryCountFlaggedByUserSince_AppliesBanScope(t *testing.T) {
	for _, scope := range []service.ContentModerationBanScope{
		{CyberPolicy: true},
		{KeywordBlock: true},
		{CyberPolicy: true, AuditAPI: true},
	} {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		since := time.Now().Add(-time.Hour)
		mock.ExpectQuery(regexp.QuoteMeta(`AND (($3::bool AND action = 'cyber_policy')
    OR ($4::bool AND action = 'keyword_block')
    OR ($5::bool AND action IN ('block', 'allow')))`)).
			WithArgs(int64(1001), since, scope.CyberPolicy, scope.KeywordBlock, scope.AuditAPI).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
		count, err := NewContentModerationRepository(db).CountFlaggedByUserSince(context.Background(), 1001, since, scope)
		require.NoError(t, err)
		require.Equal(t, 2, count)
		require.NoError(t, mock.ExpectationsWereMet())
		_ = db.Close()
	}
}

func TestPromptTextCompressionRoundTrip(t *testing.T) {
	empty, err := compressPromptText("")
	require.NoError(t, err)
	require.Nil(t, empty, "空文本写入 NULL")
	text := strings.Repeat("第一行\n  缩进 <system-reminder>\x00", 5000)
	data, err := compressPromptText(text)
	require.NoError(t, err)
	raw, ok := data.([]byte)
	require.True(t, ok)
	require.Less(t, len(raw), len(text)/10)
	got, err := decompressPromptText(raw)
	require.NoError(t, err)
	require.Equal(t, text, got)
}

// 一键删除先定下当时最大的 id，再按批删到删不满一批为止；空表不发 DELETE。
func TestContentModerationRepositoryDeleteAllPromptRecords(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	repo, ok := NewContentModerationRepository(db).(service.UserPromptRecordRepository)
	require.True(t, ok)

	snapshot := regexp.QuoteMeta(`SELECT MAX(id) FROM user_prompt_records`)
	batchDelete := `DELETE FROM user_prompt_records\s+WHERE id IN \(SELECT id FROM user_prompt_records WHERE id <= \$1 ORDER BY id LIMIT \$2\)`
	mock.ExpectQuery(snapshot).WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(int64(12000)))
	mock.ExpectExec(batchDelete).WithArgs(int64(12000), promptRecordCleanupBatch).WillReturnResult(sqlmock.NewResult(0, promptRecordCleanupBatch))
	mock.ExpectExec(batchDelete).WithArgs(int64(12000), promptRecordCleanupBatch).WillReturnResult(sqlmock.NewResult(0, promptRecordCleanupBatch))
	mock.ExpectExec(batchDelete).WithArgs(int64(12000), promptRecordCleanupBatch).WillReturnResult(sqlmock.NewResult(0, 1999))
	deleted, err := repo.DeleteAllPromptRecords(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 2*promptRecordCleanupBatch+1999, deleted)

	mock.ExpectQuery(snapshot).WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(nil))
	deleted, err = repo.DeleteAllPromptRecords(context.Background())
	require.NoError(t, err)
	require.Zero(t, deleted)

	require.NoError(t, mock.ExpectationsWereMet())
	mock.ExpectClose()
	require.NoError(t, db.Close())
}
