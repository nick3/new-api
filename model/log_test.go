package model

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func verifyLogRequestDedup(t *testing.T) {
	t.Helper()
	previousPolicy := activeLogRequestPolicy.Load()
	t.Cleanup(func() { activeLogRequestPolicy.Store(previousPolicy) })
	t.Setenv("LOG_REQUEST_DEDUP_MODE", "write")
	t.Setenv("LOG_REQUEST_DEDUP_USERS", "42")
	require.NoError(t, configureLogRequestDedup())
	previousRetention := common.DetailedLogRetentionDays
	common.DetailedLogRetentionDays = 0
	t.Cleanup(func() { common.DetailedLogRetentionDays = previousRetention })
	dayStart := (time.Now().Unix()/86400 - 2) * 86400
	body := ` { "messages" : [{"role":"user","content":"` + strings.Repeat("历史记录🧪", 1600) + `"}], "temperature":1.00 } `
	response := LargeText(" raw response 世界 ")
	ctx := context.Background()
	var ids []int
	for i, userID := range []int{42, 42, 43} {
		now := dayStart + int64(i)
		summary := &Log{UserId: userID, TokenId: 11, CreatedAt: now}
		require.NoError(t, LOG_DB.Create(summary).Error)
		require.NoError(t, saveLogDetail(LOG_DB, userID, &LogDetail{
			LogId: summary.Id, CreatedAt: now, RequestBody: LargeText(body), ResponseBody: response,
		}))
		ids = append(ids, summary.Id)
	}
	// A retry with different bytes must preserve the first successful write.
	require.NoError(t, saveLogDetail(LOG_DB, 42, &LogDetail{
		LogId: ids[0], CreatedAt: dayStart, RequestBody: LargeText(strings.ReplaceAll(body, "历史", "更新")), ResponseBody: "retry",
	}))
	var chunks int64
	require.NoError(t, LOG_DB.Model(&LogRequestChunk{}).Where("user_id = ? AND bucket_day = ?", 42, dayStart/86400).Count(&chunks).Error)
	assert.EqualValues(t, 1, chunks)
	var raw []LogDetail
	require.NoError(t, LOG_DB.Where("log_id IN ?", ids).Order("log_id").Find(&raw).Error)
	require.Len(t, raw, 3)
	assert.NotNil(t, raw[0].RequestDay)
	assert.NotNil(t, raw[1].RequestDay)
	assert.Nil(t, raw[2].RequestDay)
	assert.Equal(t, body, string(raw[2].RequestBody))
	t.Setenv("LOG_REQUEST_DEDUP_MODE", "off")
	require.NoError(t, configureLogRequestDedup())
	batch, err := GetLogDetailsByIDs(ids)
	require.NoError(t, err)
	require.Len(t, batch, 3)
	for _, id := range ids {
		assert.Equal(t, body, string(batch[id].RequestBody))
		assert.Equal(t, response, batch[id].ResponseBody)
	}
	denied, err := GetLogDetail(ctx, ids[0], LogDetailScope{UserId: 43, TokenId: 11})
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
	assert.Nil(t, denied)
	allowed, err := GetLogDetail(ctx, ids[0], LogDetailScope{UserId: 42, TokenId: 11})
	require.NoError(t, err)
	require.NotNil(t, allowed)
	assert.Equal(t, LargeText(body), allowed.RequestBody)
	assert.Equal(t, response, allowed.ResponseBody)

	for i := range 2 {
		deleted, err := deleteExpiredLogDetailBatch(ctx, dayStart+int64(i+1), 1)
		require.NoError(t, err)
		require.EqualValues(t, 1, deleted)
		if i == 1 && LOG_DB.Dialector.Name() == "postgres" {
			// Both old manifests have expired. A delayed publisher can still
			// share their bucket before the cleaner acquires its exclusive lock.
			t.Run("cleanup_waits_for_publisher", func(t *testing.T) {
				verifyPostgresLogRequestCleanup(t, ids[1], dayStart, body)
			})
		}
		chunksDeleted, err := deleteExpiredLogRequestChunkBatch(ctx, dayStart+86400, 1)
		require.NoError(t, err)
		assert.EqualValues(t, i, chunksDeleted)
		if i == 0 {
			remaining, err := GetLogDetail(ctx, ids[1], LogDetailScope{UserId: 42})
			require.NoError(t, err)
			require.NotNil(t, remaining)
			assert.Equal(t, LargeText(body), remaining.RequestBody)
		}
	}
}

func verifyPostgresLogRequestCleanup(t *testing.T, id int, dayStart int64, body string) {
	t.Helper()
	pool, err := LOG_DB.DB()
	require.NoError(t, err)
	if pool.Stats().MaxOpenConnections == 1 {
		t.Skip("concurrent publisher and cleaner require two log database connections")
	}
	t.Setenv("LOG_REQUEST_DEDUP_MODE", "write")
	require.NoError(t, configureLogRequestDedup())
	db := LOG_DB
	writer := db.Begin()
	require.NoError(t, writer.Error)
	defer writer.Rollback()
	require.NoError(t, saveLogDetail(writer, 42, &LogDetail{LogId: id, CreatedAt: dayStart, RequestBody: LargeText(body)}))

	require.NoError(t, db.Connection(func(cleaner *gorm.DB) error {
		if err := cleaner.Exec("SET default_transaction_isolation = 'repeatable read'").Error; err != nil {
			return err
		}
		defer cleaner.Exec("RESET default_transaction_isolation")
		var pid int
		if err := cleaner.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
			return err
		}
		LOG_DB = cleaner
		var deleted int64
		var cleanErr error
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			deleted, cleanErr = deleteExpiredLogRequestChunkBatch(ctx, dayStart+86400, 1)
		}()
		defer func() {
			cancel()
			<-done
			LOG_DB = db
		}()
		// Observe the lock before committing. This places the GC's locking
		// SELECT before the publisher's commit regardless of scheduler timing.
		require.Eventually(t, func() bool {
			var blocked bool
			err := writer.Raw("SELECT pg_backend_pid() = ANY(pg_blocking_pids(?))", pid).Scan(&blocked).Error
			return err == nil && blocked
		}, 5*time.Second, 10*time.Millisecond)
		require.NoError(t, writer.Commit().Error)
		<-done
		require.NoError(t, cleanErr)
		require.Zero(t, deleted, "a committed manifest still references the bucket")
		return nil
	}))

	details, err := GetLogDetailsByIDs([]int{id})
	require.NoError(t, err)
	require.NotNil(t, details[id])
	assert.Equal(t, body, string(details[id].RequestBody))
	require.NoError(t, db.Where("log_id = ?", id).Delete(&LogDetail{}).Error)
}

func TestLogDetailMigrationAndScopedMetadata(t *testing.T) {
	for _, separate := range []bool{false, true} {
		name := "shared"
		if separate {
			name = "separate"
		}
		t.Run(name, func(t *testing.T) {
			previousDB, previousLogDB := DB, LOG_DB
			previousMainType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
			previousPath, previousMaster := common.SQLitePath, common.IsMasterNode
			previousConsume, previousExport := common.LogConsumeEnabled, common.DataExportEnabled
			previousRetention := common.DetailedLogRetentionDays
			t.Cleanup(func() {
				DB, LOG_DB = previousDB, previousLogDB
				common.SetMainDatabaseType(previousMainType)
				common.SetLogDatabaseType(previousLogType)
				common.SQLitePath, common.IsMasterNode = previousPath, previousMaster
				common.LogConsumeEnabled, common.DataExportEnabled = previousConsume, previousExport
				common.DetailedLogRetentionDays = previousRetention
				initCol()
			})
			common.SQLitePath = filepath.Join(t.TempDir(), "main.db")
			mainDSN := os.Getenv("MERGE_TEST_MAIN_DSN")
			if mainDSN == "" {
				mainDSN = "local"
			}
			t.Setenv("MERGE_TEST_SQL_DSN", mainDSN)
			var err error
			var mainType common.DatabaseType
			DB, mainType, err = chooseDB("MERGE_TEST_SQL_DSN", false)
			require.NoError(t, err)
			sqlDB, err := DB.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			common.SetMainDatabaseType(mainType)
			common.IsMasterNode = true
			common.LogConsumeEnabled, common.DataExportEnabled = true, false
			t.Setenv("LOG_SQL_DSN", "")
			if separate {
				common.SQLitePath = filepath.Join(t.TempDir(), "logs.db")
				logDSN := "local"
				if mainType != common.DatabaseTypeSQLite {
					logDSN = os.Getenv("MERGE_TEST_LOG_DSN")
					require.NotEmpty(t, logDSN, "external tests require a dedicated log database")
				}
				t.Setenv("LOG_SQL_DSN", logDSN)
			}
			hadMainDetails := DB.Migrator().HasTable(&LogDetail{})
			require.NoError(t, InitLogDB())
			require.NoError(t, DB.AutoMigrate(&SystemTaskLock{}))
			require.NoError(t, DB.Where("type = ?", logDetailCleanupLockType).Delete(&SystemTaskLock{}).Error)
			for _, table := range []any{&Log{}, &LogDetail{}, &LogRequestChunk{}, &LogRequestBucket{}, &AuditLog{}} {
				require.NoError(t, LOG_DB.Where("1 = 1").Delete(table).Error)
			}
			logDB := LOG_DB
			if separate {
				logSQLDB, err := logDB.DB()
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, logSQLDB.Close()) })
				assert.Equal(t, hadMainDetails, DB.Migrator().HasTable(&LogDetail{}), "external log migration must not create tables in the main database")
			}
			var version string
			versionQuery := "SELECT VERSION()"
			if mainType == common.DatabaseTypeSQLite {
				versionQuery = "SELECT sqlite_version()"
			}
			require.NoError(t, logDB.Raw(versionQuery).Scan(&version).Error)
			t.Logf("%s %s, %s log database", mainType, version, name)
			assert.True(t, logDB.Migrator().HasTable(&AuditLog{}))
			assert.True(t, logDB.Migrator().HasIndex(&LogDetail{}, "idx_log_details_created_at"))

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
			c.Request.RemoteAddr = "192.0.2.1:1234"
			c.Set("username", "merge-test")
			other := NewLogOther()
			require.True(t, other.SetPublic("model_price", 1.25))
			require.True(t, other.SetAdmin("reject_reason", "policy rejection"))
			require.True(t, other.SetRoot("node_name", "private-node"))
			request, response := `{"input":"hello"}`, `{"output":"world"}`
			RecordConsumeLog(c, 42, RecordConsumeLogParams{
				TokenId: 11, Other: other, Quota: 123,
				Content:            []*common.Message{common.NewMessage("Model test")},
				RequestBodyPreview: request, ResponseBodyPreview: response,
			})
			common.CapturePayloadStringForLog(c, constant.ContextKeyLoggedRequestBody, request)
			common.CapturePayloadStringForLog(c, constant.ContextKeyLoggedResponseBody, response)
			errorOther := NewLogOther()
			require.True(t, errorOther.SetPublic("model_price", 1.25))
			require.True(t, errorOther.SetAdmin("reject_reason", "policy rejection"))
			require.True(t, errorOther.SetRoot("node_name", "private-node"))
			RecordErrorLog(c, 42, 1, "test", "", "Request rejected", 11, 1, false, "default", errorOther)
			for range 2 {
				require.NoError(t, migrateLOGDB())
			}
			var stored []*Log
			require.NoError(t, logDB.Order("id").Find(&stored).Error)
			require.Len(t, stored, 2)
			assert.Equal(t, 123, stored[0].Quota)
			assert.Equal(t, "Model test", stored[0].Content)
			assert.Equal(t, "Request rejected", stored[1].Content)
			savedDetails, err := GetLogDetailsByIDs([]int{stored[0].Id, stored[1].Id})
			require.NoError(t, err)
			for _, entry := range stored {
				entry.Detail = savedDetails[entry.Id]
			}
			for _, entry := range stored {
				assert.Equal(t, "192.0.2.1", entry.Ip)
				wantOther := other.JSONString()
				if entry.Type == LogTypeError {
					wantOther = errorOther.JSONString()
				}
				assert.JSONEq(t, wantOther, entry.Other)
				require.NotNil(t, entry.Detail)
				assert.Equal(t, LargeText(request), entry.Detail.RequestBody)
				assert.Equal(t, LargeText(response), entry.Detail.ResponseBody)
			}
			filter := LogFilter{Type: LogTypeConsume}
			allLogs, total, err := GetAllLogs(filter, 0, 10)
			require.NoError(t, err)
			require.EqualValues(t, 1, total)
			require.Len(t, allLogs, 1)
			assert.Nil(t, allLogs[0].Detail)
			assert.True(t, allLogs[0].HasDetail)
			assert.Equal(t, stored[0].Id, allLogs[0].DetailId)
			filteredUserLogs, total, err := GetUserLogs(42, filter, 0, 10)
			require.NoError(t, err)
			require.EqualValues(t, 1, total)
			require.Len(t, filteredUserLogs, 1)
			assert.Nil(t, filteredUserLogs[0].Detail)
			assert.True(t, filteredUserLogs[0].HasDetail)
			assert.Equal(t, stored[0].Id, filteredUserLogs[0].DetailId)

			var exported []*Log
			require.NoError(t, StreamUserLogs(context.Background(), 42, filter, func(log *Log) error {
				exported = append(exported, log)
				return nil
			}))
			require.Len(t, exported, 1)
			assert.JSONEq(t, filteredUserLogs[0].Other, exported[0].Other)
			assert.Equal(t, 1, exported[0].Id)
			assert.Empty(t, exported[0].ChannelName)
			assert.Nil(t, exported[0].Detail, "CSV exports do not load request or response bodies")

			userLogs, err := GetLogByTokenId(11)
			require.NoError(t, err)
			require.Len(t, userLogs, 2)
			for _, entry := range userLogs {
				assert.Nil(t, entry.Detail)
				assert.True(t, entry.HasDetail)
				wantOther := `{"model_price":1.25}`
				if entry.Type == LogTypeConsume {
					wantOther = `{"model_price":1.25,"content_parts":[{"key":"Model test"}]}`
				}
				assert.JSONEq(t, wantOther, entry.Other)
			}
			require.Error(t, logDB.Create(stored[0].Detail).Error, "detail primary key must survive repeated migration")
			require.NoError(t, logDB.Create(&AuditLog{EventId: "retained-audit", CreatedAt: 1}).Error)
			require.NoError(t, logDB.Model(&LogDetail{}).Where("log_id = ?", stored[0].Id).
				Update("created_at", time.Now().AddDate(0, 0, -3).Unix()).Error)
			common.DetailedLogRetentionDays = 1
			pruneExpiredLogDetails(context.Background())
			for _, tc := range []struct {
				model any
				count int64
			}{{&Log{}, 2}, {&LogDetail{}, 1}, {&AuditLog{}, 1}} {
				var count int64
				require.NoError(t, logDB.Model(tc.model).Count(&count).Error)
				assert.Equal(t, tc.count, count)
			}
			verifyLogRequestDedup(t)
		})
	}
}

func TestResolveLogPayloadsFallsBackToBodyStorageFullText(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	body := `{"message":"` + strings.Repeat("a", 9000) + `"}`
	storage, err := common.CreateBodyStorage([]byte(body))
	if err != nil {
		t.Fatalf("CreateBodyStorage failed: %v", err)
	}
	defer storage.Close()

	ctx.Set(common.KeyBodyStorage, storage)
	common.CapturePayloadPreviewForLog(ctx, constant.ContextKeyLoggedRequestBody, []byte(body[:8192]))

	request, response := resolveLogPayloads(ctx, "", "")
	if response != "" {
		t.Fatalf("expected empty response payload, got %q", response)
	}
	if request != body {
		t.Fatalf("expected full request payload, got length=%d want=%d", len(request), len(body))
	}
}

func TestResolveLogPayloadsPrefersCapturedStructuredRequestBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	rawBody := `{"input":"original"}`
	transformedBody := `{"messages":[{"role":"user","content":"converted"}]}`

	storage, err := common.CreateBodyStorage([]byte(rawBody))
	if err != nil {
		t.Fatalf("CreateBodyStorage failed: %v", err)
	}
	defer storage.Close()

	ctx.Set(common.KeyBodyStorage, storage)
	common.CapturePayloadStringForLog(ctx, constant.ContextKeyLoggedRequestBody, transformedBody)

	request, _ := resolveLogPayloads(ctx, "", "")
	if request != transformedBody {
		t.Fatalf("expected transformed request payload, got %q", request)
	}
}

func useLogPerformanceDatabase(t testing.TB) {
	t.Helper()
	previousDB, previousLogDB := DB, LOG_DB
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	previousPath, previousMemory := common.SQLitePath, common.MemoryCacheEnabled
	t.Cleanup(func() {
		DB, LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousMain, previousLog)
		common.SQLitePath, common.MemoryCacheEnabled = previousPath, previousMemory
		initCol()
	})
	common.MemoryCacheEnabled = false
	for i, name := range []string{"LOG_PERF_MAIN_DSN", "LOG_PERF_LOG_DSN"} {
		common.SQLitePath = filepath.Join(t.TempDir(), "logs.db")
		db, typ, err := chooseDB(name, false)
		require.NoError(t, err)
		db = db.Session(&gorm.Session{Logger: db.Logger.LogMode(gormlogger.Silent)})
		sqlDB, err := db.DB()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
		if i == 0 {
			DB = db
			common.SetMainDatabaseType(typ)
			require.NoError(t, DB.AutoMigrate(&Channel{}, &SystemTaskLock{}))
			require.NoError(t, DB.Where("type = ?", logDetailCleanupLockType).Delete(&SystemTaskLock{}).Error)
			continue
		}
		LOG_DB = db
		common.SetLogDatabaseType(typ)
		require.NoError(t, LOG_DB.AutoMigrate(&Log{}, &LogDetail{}))
		for _, table := range []any{&LogDetail{}, &Log{}} {
			require.NoError(t, LOG_DB.Where("1 = 1").Delete(table).Error)
		}
	}
	mainDB := DB
	t.Cleanup(func() {
		require.NoError(t, mainDB.Where("type = ?", logDetailCleanupLockType).Delete(&SystemTaskLock{}).Error)
	})
	initCol()
}

func TestLogDetailWriteDeadline(t *testing.T) {
	useLogPerformanceDatabase(t)
	var deadline time.Time
	require.NoError(t, LOG_DB.Callback().Create().Before("gorm:create").Register("test:detail-deadline", func(tx *gorm.DB) {
		deadline, _ = tx.Statement.Context.Deadline()
	}))
	t.Cleanup(func() { require.NoError(t, LOG_DB.Callback().Create().Remove("test:detail-deadline")) })
	start := time.Now()
	require.NoError(t, saveLogDetail(LOG_DB, 0, &LogDetail{LogId: 1, ResponseBody: "ok"}))
	require.True(t, deadline.After(start), "an unbounded caller must still get a deadline")
	assert.LessOrEqual(t, time.Until(deadline), 30*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, saveLogDetail(LOG_DB.WithContext(ctx), 0, &LogDetail{LogId: 2, ResponseBody: "ok"}))
	parentDeadline, _ := ctx.Deadline()
	assert.Equal(t, parentDeadline, deadline)
}

func TestLogListsDoNotLoadBodies(t *testing.T) {
	useLogPerformanceDatabase(t)
	entry := &Log{UserId: 42, TokenId: 11, CreatedAt: 1, Type: LogTypeConsume}
	require.NoError(t, LOG_DB.Create(entry).Error)
	body := LargeText(strings.Repeat("x", 1<<20))
	require.NoError(t, LOG_DB.Create(&LogDetail{LogId: entry.Id, RequestBody: body, ResponseBody: body}).Error)
	for _, query := range []struct {
		name string
		run  func() ([]*Log, error)
	}{
		{"admin", func() ([]*Log, error) { logs, _, err := GetAllLogs(LogFilter{}, 0, 100); return logs, err }},
		{"user", func() ([]*Log, error) { logs, _, err := GetUserLogs(42, LogFilter{}, 0, 100); return logs, err }},
		{"token", func() ([]*Log, error) { return GetLogByTokenId(11) }},
	} {
		t.Run(query.name, func(t *testing.T) {
			logs, err := query.run()
			require.NoError(t, err)
			require.Len(t, logs, 1)
			assert.True(t, logs[0].Detail == nil, "list must not read saved bodies")
			assert.True(t, logs[0].HasDetail)
			assert.Equal(t, entry.Id, logs[0].DetailId)
			encoded, err := common.Marshal(logs)
			require.NoError(t, err)
			assert.Less(t, len(encoded), 2048, "response size must be independent of body size")
		})
	}
}

func TestDeleteOldLogsRespectsBatchLimit(t *testing.T) {
	useLogPerformanceDatabase(t)
	for i := range 9 {
		require.NoError(t, LOG_DB.Create(&Log{UserId: 42, CreatedAt: int64(i + 1)}).Error)
	}
	deleted, err := DeleteOldLogBatch(context.Background(), 8, 3)
	require.NoError(t, err)
	assert.EqualValues(t, 3, deleted)
	var remaining int64
	require.NoError(t, LOG_DB.Model(&Log{}).Count(&remaining).Error)
	assert.EqualValues(t, 6, remaining)
	for _, want := range []int64{3, 1, 0} {
		deleted, err = DeleteOldLogBatch(context.Background(), 8, 3)
		require.NoError(t, err)
		assert.Equal(t, want, deleted)
	}
	var retained []int64
	require.NoError(t, LOG_DB.Model(&Log{}).Order("created_at").Pluck("created_at", &retained).Error)
	assert.Equal(t, []int64{8, 9}, retained)
}

func BenchmarkLogListPayloads(b *testing.B) {
	useLogPerformanceDatabase(b)
	body := LargeText(strings.Repeat("x", 1<<20))
	for range 100 {
		entry := &Log{UserId: 42, CreatedAt: 1, Type: LogTypeConsume}
		require.NoError(b, LOG_DB.Create(entry).Error)
		require.NoError(b, LOG_DB.Create(&LogDetail{LogId: entry.Id, RequestBody: body}).Error)
	}
	b.ReportAllocs()
	b.ResetTimer()
	var size int
	for range b.N {
		logs, _, err := GetUserLogs(42, LogFilter{}, 0, 100)
		require.NoError(b, err)
		encoded, err := common.Marshal(logs)
		require.NoError(b, err)
		size = len(encoded)
	}
	b.ReportMetric(float64(size), "response-bytes")
}

func TestLogDetailAccessAndExpiry(t *testing.T) {
	useLogPerformanceDatabase(t)
	require.NoError(t, LOG_DB.Create(&Log{UserId: 2, CreatedAt: 1}).Error)
	entries := []Log{
		{UserId: 2, TokenId: 22, CreatedAt: 1},
		{UserId: 1, TokenId: 11, CreatedAt: 2},
		{UserId: 1, TokenId: 12, CreatedAt: 3},
	}
	for i := range entries {
		require.NoError(t, LOG_DB.Create(&entries[i]).Error)
	}
	entry := entries[1]
	require.NoError(t, LOG_DB.Create(&LogDetail{LogId: entry.Id, RequestBody: "complete request", ResponseBody: "complete response"}).Error)
	listed, _, err := GetUserLogs(1, LogFilter{}, 1, 1)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, 2, listed[0].Id)
	assert.Equal(t, entry.Id, listed[0].DetailId)
	assert.NotEqual(t, listed[0].Id, listed[0].DetailId)
	// A different page size still provides the same stable detail identifier.
	listed, _, err = GetUserLogs(1, LogFilter{}, 0, 2)
	require.NoError(t, err)
	assert.Equal(t, entry.Id, listed[1].DetailId)
	for _, tc := range []struct {
		name    string
		scope   LogDetailScope
		allowed bool
	}{
		{"owner", LogDetailScope{UserId: 1}, true},
		{"own token", LogDetailScope{UserId: 1, TokenId: 11}, true},
		{"administrator", LogDetailScope{UserId: 9, Admin: true}, true},
		{"anonymous", LogDetailScope{}, false},
		{"other user", LogDetailScope{UserId: 2}, false},
		{"other token of same user", LogDetailScope{UserId: 1, TokenId: 12}, false},
		{"token of wrong user", LogDetailScope{UserId: 2, TokenId: 11}, false},
		{"admin token stays scoped", LogDetailScope{UserId: 1, TokenId: 12, Admin: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detail, err := GetLogDetail(context.Background(), entry.Id, tc.scope)
			if !tc.allowed {
				assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
				assert.Nil(t, detail)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, detail)
			assert.Equal(t, LargeText("complete request"), detail.RequestBody)
			assert.Equal(t, LargeText("complete response"), detail.ResponseBody)
		})
	}
	missing, err := GetLogDetail(context.Background(), entries[2].Id, LogDetailScope{UserId: 1})
	require.NoError(t, err)
	assert.Nil(t, missing)
	require.NoError(t, LOG_DB.Where("log_id = ?", entry.Id).Delete(&LogDetail{}).Error)
	expired, err := GetLogDetail(context.Background(), entry.Id, LogDetailScope{UserId: 1})
	require.NoError(t, err)
	assert.Nil(t, expired)
	listed, _, err = GetUserLogs(1, LogFilter{}, 0, 2)
	require.NoError(t, err)
	assert.False(t, listed[1].HasDetail)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = GetUserLogsWithContext(ctx, 1, LogFilter{}, 0, 100)
	assert.ErrorIs(t, err, context.Canceled)
	_, _, err = GetAllLogsWithContext(ctx, LogFilter{}, 0, 100)
	assert.ErrorIs(t, err, context.Canceled)
	_, err = GetLogByTokenIdWithContext(ctx, 11)
	assert.ErrorIs(t, err, context.Canceled)
	_, err = GetLogDetail(ctx, entry.Id, LogDetailScope{UserId: 1})
	assert.ErrorIs(t, err, context.Canceled)
	_, err = DeleteOldLogBatch(ctx, 8, 3)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestLogRetentionBatchAndLease(t *testing.T) {
	useLogPerformanceDatabase(t)
	for i := range 7 {
		require.NoError(t, LOG_DB.Create(&LogDetail{LogId: i + 1, CreatedAt: int64(i + 1), RequestBody: "retained body"}).Error)
	}
	for _, want := range []int64{2, 2, 1, 0} {
		deleted, err := deleteExpiredLogDetailBatch(context.Background(), 6, 2)
		require.NoError(t, err)
		assert.Equal(t, want, deleted)
	}
	var retained []int64
	require.NoError(t, LOG_DB.Model(&LogDetail{}).Order("created_at").Pluck("created_at", &retained).Error)
	assert.Equal(t, []int64{6, 7}, retained)

	acquired, err := acquireLogDetailCleanupLease(context.Background(), "first-master")
	require.NoError(t, err)
	require.True(t, acquired)
	acquired, err = acquireLogDetailCleanupLease(context.Background(), "second-master")
	require.NoError(t, err)
	assert.False(t, acquired)
	require.NoError(t, DB.Model(&SystemTaskLock{}).
		Where("type = ?", logDetailCleanupLockType).Update("locked_until", 1).Error)
	acquired, err = acquireLogDetailCleanupLease(context.Background(), "second-master")
	require.NoError(t, err)
	assert.True(t, acquired)

	require.NoError(t, DB.Where("type = ?", logDetailCleanupLockType).Delete(&SystemTaskLock{}).Error)
	type leaseResult struct {
		acquired bool
		err      error
	}
	start := make(chan struct{})
	results := make(chan leaseResult, 2)
	for _, owner := range []string{"competing-master-a", "competing-master-b"} {
		go func() {
			<-start
			acquired, err := acquireLogDetailCleanupLease(context.Background(), owner)
			results <- leaseResult{acquired, err}
		}()
	}
	close(start)
	winners := 0
	for range 2 {
		result := <-results
		assert.NoError(t, result.err)
		if result.acquired {
			winners++
		}
	}
	assert.Equal(t, 1, winners, "only one master may run a retention pass")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = deleteExpiredLogDetailBatch(ctx, 10, 2)
	assert.ErrorIs(t, err, context.Canceled)
	assert.ErrorIs(t, WaitLogCleanupBatch(ctx), context.Canceled)
	_, err = acquireLogDetailCleanupLease(ctx, "cancelled-master")
	assert.ErrorIs(t, err, context.Canceled)
}

func TestUserLogCountStaysExactAboveTenThousand(t *testing.T) {
	useLogPerformanceDatabase(t)
	entries := make([]Log, 10001)
	for i := range entries {
		entries[i] = Log{UserId: 42, CreatedAt: 1}
	}
	require.NoError(t, LOG_DB.CreateInBatches(entries, 100).Error)
	logs, total, err := GetUserLogs(42, LogFilter{}, -1, -1)
	require.NoError(t, err)
	assert.EqualValues(t, 10001, total)
	assert.Len(t, logs, common.ItemsPerPage)
	logs, _, err = GetAllLogs(LogFilter{}, -1, 1000)
	require.NoError(t, err)
	assert.Len(t, logs, 100)
}

func TestInlineLogDetailBeforeMasterMigration(t *testing.T) {
	t.Setenv("LOG_PERF_MAIN_DSN", "local")
	t.Setenv("LOG_PERF_LOG_DSN", "local")
	useLogPerformanceDatabase(t)
	require.NoError(t, LOG_DB.Migrator().DropTable(&LogDetail{}))
	require.NoError(t, LOG_DB.Exec("CREATE TABLE log_details (log_id INTEGER PRIMARY KEY, request_body TEXT, response_body TEXT, created_at BIGINT)").Error)

	previous := activeLogRequestPolicy.Load()
	t.Cleanup(func() { activeLogRequestPolicy.Store(previous) })
	t.Setenv("LOG_REQUEST_DEDUP_USERS", "42")
	body := `{"messages":[{"content":"` + strings.Repeat("agent history ", 1200) + `"}]}`
	for _, mode := range []string{"off", "observe"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("LOG_REQUEST_DEDUP_MODE", mode)
			require.NoError(t, configureLogRequestDedup())
			log := &Log{UserId: 42, CreatedAt: 1}
			require.NoError(t, LOG_DB.Create(log).Error)
			persistLogDetail(nil, log, body, "tool result")
			detail, err := GetLogDetail(context.Background(), log.Id, LogDetailScope{UserId: 42})
			require.NoError(t, err)
			require.NotNil(t, detail)
			assert.Equal(t, LargeText(body), detail.RequestBody)
			assert.Equal(t, LargeText("tool result"), detail.ResponseBody)
		})
	}
}

func TestLogRequestObservationKeepsRawWritesAndScopesEstimates(t *testing.T) {
	previous := activeLogRequestPolicy.Load()
	t.Cleanup(func() { activeLogRequestPolicy.Store(previous) })
	t.Setenv("LOG_REQUEST_DEDUP_MODE", "observe")
	t.Setenv("LOG_REQUEST_DEDUP_USERS", "42,43")
	require.NoError(t, configureLogRequestDedup())
	body := `{"messages":[{"content":"` + strings.Repeat("abcd", 3000) + `"}]}`
	manifest, chunks := encodeLogRequest(body)
	require.Len(t, chunks, 1)
	var chunkBytes int64
	for _, chunk := range chunks {
		chunkBytes += int64(len(chunk))
	}
	for _, req := range []struct {
		user int
		day  int64
	}{{42, 1}, {42, 1}, {43, 1}, {42, 2}, {44, 2}} {
		representation, pending := planLogRequest(req.user, req.day*86400, body)
		assert.Empty(t, representation)
		assert.Empty(t, pending)
	}
	window := activeLogRequestPolicy.Load().observe.window
	assert.EqualValues(t, 4, window.requests)
	assert.EqualValues(t, 3, window.newChunks)
	assert.EqualValues(t, 4*len(body), window.inputBytes)
	assert.Equal(t, int64(4*len(manifest))+3*chunkBytes, window.projectedBytes)

	t.Setenv("LOG_REQUEST_DEDUP_USERS", "42,invalid")
	require.Error(t, configureLogRequestDedup())
}

func TestLogRequestCodecRoundTripAndReuse(t *testing.T) {
	a := `{"role":"system", "content":"` + strings.Repeat("猫", 3000) + `\u0041"}`
	b := `{"role":"user","content":"` + strings.Repeat("b", 5000) + `"}`
	c := `{"role":"user","content":"` + strings.Repeat("c", 5000) + `"}`
	body := " \n" + `{"model":"one","mess\u0061ges" : [ ` + a + ",\r\n" + b +
		`], "messages":[` + a + `],"temperature":1.0e-1}` + "\t"
	manifest, chunks := encodeLogRequest(body)
	require.NotEmpty(t, manifest)
	keys, err := logRequestChunkKeys(manifest)
	require.NoError(t, err)
	assert.Len(t, keys, 2)
	require.Len(t, chunks, 2)
	recovered, err := decodeLogRequest(manifest, chunks)
	require.NoError(t, err)
	assert.Equal(t, body, recovered)

	branch := `{"messages":[` + b + "," + c + "," + a + `],"model":"two"}`
	branched, branchChunks := encodeLogRequest(branch)
	require.Len(t, branchChunks, 3)
	for key, raw := range chunks {
		assert.Equal(t, raw, branchChunks[key])
	}
	recovered, err = decodeLogRequest(branched, branchChunks)
	require.NoError(t, err)
	assert.Equal(t, branch, recovered)

	for _, key := range keys {
		raw := chunks[key]
		delete(chunks, key)
		_, err = decodeLogRequest(manifest, chunks)
		require.Error(t, err)
		chunks[key] = strings.Repeat("x", len(raw))
		_, err = decodeLogRequest(manifest, chunks)
		require.Error(t, err)
		chunks[key] = raw
	}
	_, err = decodeLogRequest(strings.Replace(manifest, "one", "two", 1), chunks)
	require.Error(t, err)
	for _, bad := range []string{"", "null", "{}", strings.Replace(manifest, `"v":1`, `"v":2`, 1)} {
		_, err = logRequestChunkKeys(bad)
		assert.Error(t, err)
	}
}

func TestLogRequestCodecProtocolFields(t *testing.T) {
	longText := `"` + strings.Repeat("abc🦊", 42000) + `"`
	obj := `{"text":` + longText + `}`
	for _, field := range []string{
		`"input":` + longText, `"input":[` + obj + `]`, `"contents":[` + obj + `]`,
		`"tools":[` + obj + `]`, `"system":` + longText, `"system":[` + obj + `]`,
		`"instructions":` + longText, `"systemInstruction":` + obj,
	} {
		body := "{" + field + "}"
		manifest, chunks := encodeLogRequest(body)
		require.NotEmpty(t, manifest)
		require.Greater(t, len(chunks), 1)
		for _, raw := range chunks {
			assert.LessOrEqual(t, len(raw), 256<<10)
			assert.Equal(t, raw, strings.ToValidUTF8(raw, "?"))
		}
		recovered, err := decodeLogRequest(manifest, chunks)
		require.NoError(t, err)
		assert.Equal(t, body, recovered)
	}

	entry := `{"role":"user","content":"` + strings.Repeat("a", 350) + `"}`
	prefix := strings.Repeat(entry+",", 24)
	first, reused := encodeLogRequest(`{"messages":[` + prefix + entry + `]}`)
	require.NotEmpty(t, first)
	require.NotEmpty(t, reused)
	nextBody := `{"messages":[` + prefix + entry + "," + entry + `]}`
	next, chunks := encodeLogRequest(nextBody)
	for key, raw := range reused {
		assert.Equal(t, raw, chunks[key])
	}
	recovered, err := decodeLogRequest(next, chunks)
	require.NoError(t, err)
	assert.Equal(t, nextBody, recovered)

	for _, body := range []string{
		`{"input":"short"}`, `{"unrelated":` + longText + `}`, `{"messages":` + longText + `}`,
		`{"instructions":[` + obj + `]}`, `{"input":` + obj + `}`, `{"systemInstruction":` + longText + `}`,
		`{"messages":[` + obj + `,42]}`, `{"messages":[` + obj + `]}` + " trailing",
		`[` + obj + `]`, `{"contents":[` + obj + `],"x":"` + string([]byte{255}) + `"}`,
	} {
		manifest, chunks := encodeLogRequest(body)
		assert.Empty(t, manifest)
		assert.Empty(t, chunks)
	}
}

func TestSQLiteLogDetailReadsCommittedBodyWhileWriterIsActive(t *testing.T) {
	// Use the production WAL and transaction mode. A zero busy timeout makes a
	// reader that tries to acquire the active writer's lock fail immediately.
	dsn := filepath.Join(t.TempDir(), "logs.db") + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(0)&_txlock=immediate"
	db, err := gorm.Open(sqlite.Open(dsn), newGormConfig(true))
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(2)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	previousDB, previousType := LOG_DB, common.LogDatabaseType()
	LOG_DB = db
	common.SetLogDatabaseType(common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		LOG_DB = previousDB
		common.SetLogDatabaseType(previousType)
	})
	require.NoError(t, db.AutoMigrate(&Log{}, &LogDetail{}))
	entry := &Log{UserId: 42}
	require.NoError(t, db.Create(entry).Error)
	require.NoError(t, db.Create(&LogDetail{LogId: entry.Id, RequestBody: "committed"}).Error)

	writer := db.Begin()
	require.NoError(t, writer.Error)
	defer writer.Rollback()
	require.NoError(t, writer.Model(&LogDetail{}).Where("log_id = ?", entry.Id).Update("request_body", "pending").Error)

	detail, err := GetLogDetail(context.Background(), entry.Id, LogDetailScope{UserId: 42})
	require.NoError(t, err)
	require.NotNil(t, detail)
	assert.Equal(t, LargeText("committed"), detail.RequestBody)
}
