package model

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	sqlitedriver "github.com/glebarez/go-sqlite"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The day comes first so retention can find expired buckets by a primary-key range.
type LogRequestBucket struct {
	BucketDay int64 `gorm:"primaryKey;autoIncrement:false"`
	UserID    int   `gorm:"primaryKey;autoIncrement:false"`
}

type LogRequestChunk struct {
	BucketDay int64     `gorm:"primaryKey;autoIncrement:false"`
	UserID    int       `gorm:"primaryKey;autoIncrement:false"`
	Digest    string    `gorm:"type:char(64);primaryKey"`
	Body      LargeText `gorm:"not null"`
}

const logRequestQueryBatch = 200
const logRequestInsertBytes = 1 << 20

var (
	errLogRequestBucketExpired = errors.New("log request bucket expired")
	errLogRequestBucketMissing = errors.New("log request bucket missing")
)

func logDetailRetentionDays() int {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	return common.DetailedLogRetentionDays
}

func logDetailSnapshot(db *gorm.DB) *sql.TxOptions {
	if db.Dialector.Name() == "sqlite" {
		// ReadOnly selects BEGIN even when writers use _txlock=immediate.
		return &sql.TxOptions{ReadOnly: true}
	}
	return &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
}

// The cleaner calls this before checking for live manifests. SQLite takes its
// database write lock on the UPDATE; a SELECT would only start a read snapshot.
func lockExistingLogRequestBucket(tx *gorm.DB, day int64, userID int) (bool, error) {
	query := tx.Model(&LogRequestBucket{}).Where("bucket_day = ? AND user_id = ?", day, userID)
	if tx.Dialector.Name() == "sqlite" {
		result := query.UpdateColumn("user_id", userID)
		return result.RowsAffected > 0, result.Error
	}
	var bucket LogRequestBucket
	result := lockForUpdate(query).Limit(1).Find(&bucket)
	return result.RowsAffected > 0, result.Error
}

func lockLogRequestBucketForWrite(tx *gorm.DB, bucket LogRequestBucket, create bool) error {
	switch tx.Dialector.Name() {
	case "mysql":
		if !create {
			// MySQL 5.7 and 8 both support this shared lock syntax.
			var held int
			result := tx.Raw("SELECT user_id FROM log_request_buckets WHERE bucket_day = ? AND user_id = ? LOCK IN SHARE MODE",
				bucket.BucketDay, bucket.UserID).Scan(&held)
			if result.Error != nil || result.RowsAffected > 0 {
				return result.Error
			}
			// Under REPEATABLE READ the missing key has a gap lock. Release it
			// before inserting, so racing creators never upgrade shared gap locks.
			return errLogRequestBucketMissing
		}
	case "postgres":
		var held LogRequestBucket
		result := tx.Clauses(clause.Locking{Strength: "SHARE"}).
			Where("bucket_day = ? AND user_id = ?", bucket.BucketDay, bucket.UserID).Limit(1).Find(&held)
		if result.Error != nil || result.RowsAffected > 0 {
			return result.Error
		}
	}
	// A racing creator may have committed after the lookup. A no-op update
	// takes the row lock on that path as well. SQLite needs a write up front.
	onConflict := clause.OnConflict{
		Columns:   []clause.Column{{Name: "bucket_day"}, {Name: "user_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"user_id"}),
	}
	return tx.Clauses(onConflict).Create(&bucket).Error
}

func retryableLogRequestWrite(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "40001" || pgErr.Code == "40P01"
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return mysqlErr.Number == 1205 || mysqlErr.Number == 1213
	}
	var sqliteErr *sqlitedriver.Error
	if errors.As(err, &sqliteErr) {
		code := sqliteErr.Code() & 0xff
		return code == 5 || code == 6 // SQLITE_BUSY / SQLITE_LOCKED, including extended codes
	}
	return false
}

func saveInlineLogDetail(db *gorm.DB, detail *LogDetail) error {
	// A newer replica can receive requests before the master migrates the
	// log database. Inline details only require the original four columns.
	return db.Select("LogId", "CreatedAt", "RequestBody", "ResponseBody").
		Clauses(clause.OnConflict{DoNothing: true}).Create(detail).Error
}

func saveLogDetail(db *gorm.DB, userID int, detail *LogDetail) error {
	// Detail storage is best effort. Use one deadline for the bucket lock,
	// inserts, retries, and checking an uncertain commit.
	ctx, cancel := context.WithTimeout(db.Statement.Context, 30*time.Second)
	defer cancel()
	db = db.WithContext(ctx)
	manifest, chunks := planLogRequest(userID, detail.CreatedAt, string(detail.RequestBody))
	if manifest == "" {
		return saveInlineLogDetail(db, detail)
	}

	bucket := LogRequestBucket{BucketDay: detail.CreatedAt / 86400, UserID: userID}
	keys := slices.Sorted(maps.Keys(chunks))
	stored := *detail
	stored.RequestDay = &bucket.BucketDay
	stored.RequestUserID = &bucket.UserID
	stored.RequestBody = LargeText(manifest)
	var opts *sql.TxOptions
	if db.Dialector.Name() == "postgres" {
		opts = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	createBucket := false
	for attempt := 0; ; {
		err := db.Transaction(func(tx *gorm.DB) error {
			if err := lockLogRequestBucketForWrite(tx, bucket, createBucket); err != nil {
				return err
			}
			// The cleaner may have finished this bucket while we waited. Roll
			// back its creation if it now falls entirely outside retention.
			days := logDetailRetentionDays()
			if days > 0 && bucket.BucketDay < time.Now().AddDate(0, 0, -days).Unix()/86400 {
				return errLogRequestBucketExpired
			}
			// Claim the log ID before creating fragments. A duplicate INSERT
			// rolls back the transaction, even on a retry with a different body.
			if err := tx.Create(&stored).Error; err != nil {
				return err
			}
			return insertLogRequestChunks(tx, bucket, keys, chunks)
		}, opts)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errLogRequestBucketMissing) {
			createBucket = true
			continue
		}
		if errors.Is(err, errLogRequestBucketExpired) {
			return saveInlineLogDetail(db, detail)
		}
		if retryableLogRequestWrite(err) && attempt < 2 {
			attempt++
			select {
			case <-db.Statement.Context.Done():
				return db.Statement.Context.Err()
			case <-time.After(time.Duration(attempt) * 10 * time.Millisecond):
				continue
			}
		}
		// A previous attempt may already have committed, including when
		// the client lost the commit acknowledgement. The first body wins.
		var existing []int
		if check := db.Model(&LogDetail{}).Where("log_id = ?", detail.LogId).Pluck("log_id", &existing); check.Error == nil && len(existing) == 1 {
			return nil
		}
		return err
	}
}

func insertLogRequestChunks(tx *gorm.DB, bucket LogRequestBucket, keys []string, chunks map[string]string) error {
	for batch := range slices.Chunk(keys, logRequestQueryBatch) {
		var existing []string
		if err := tx.Model(&LogRequestChunk{}).Where("bucket_day = ? AND user_id = ? AND digest IN ?", bucket.BucketDay, bucket.UserID, batch).
			Pluck("digest", &existing).Error; err != nil {
			return err
		}
		slices.Sort(existing)
		rows := make([]LogRequestChunk, 0, len(batch))
		bytes := 0
		for _, digest := range batch {
			if _, found := slices.BinarySearch(existing, digest); found {
				continue
			}
			body := chunks[digest]
			if len(rows) > 0 && bytes+len(body) > logRequestInsertBytes {
				if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error; err != nil {
					return err
				}
				rows = rows[:0]
				bytes = 0
			}
			rows = append(rows, LogRequestChunk{BucketDay: bucket.BucketDay, UserID: bucket.UserID, Digest: digest, Body: LargeText(body)})
			bytes += len(body)
		}
		if len(rows) > 0 {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

func loadLogDetails(tx *gorm.DB, ids []int, ownerID *int) (map[int]*LogDetail, error) {
	var details []*LogDetail
	if err := tx.Where("log_id IN ?", ids).Find(&details).Error; err != nil {
		return nil, err
	}
	result := make(map[int]*LogDetail, len(details))
	byBucket := make(map[LogRequestBucket][]*LogDetail)
	for _, detail := range details {
		result[detail.LogId] = detail
		if detail.RequestDay == nil && detail.RequestUserID == nil {
			continue
		}
		if detail.RequestDay == nil || detail.RequestUserID == nil || *detail.RequestUserID <= 0 ||
			*detail.RequestDay != detail.CreatedAt/86400 || (ownerID != nil && *ownerID != *detail.RequestUserID) {
			return nil, errors.New("invalid request log bucket")
		}
		bucket := LogRequestBucket{BucketDay: *detail.RequestDay, UserID: *detail.RequestUserID}
		byBucket[bucket] = append(byBucket[bucket], detail)
	}

	for bucket, grouped := range byBucket {
		needed := make(map[string]struct{})
		for _, detail := range grouped {
			keys, err := logRequestChunkKeys(string(detail.RequestBody))
			if err != nil {
				return nil, err
			}
			for _, key := range keys {
				needed[key] = struct{}{}
			}
		}
		chunks := make(map[string]string, len(needed))
		for keys := range slices.Chunk(slices.Sorted(maps.Keys(needed)), logRequestQueryBatch) {
			var rows []LogRequestChunk
			if err := tx.Select("digest", "body").Where("bucket_day = ? AND user_id = ? AND digest IN ?", bucket.BucketDay, bucket.UserID, keys).Find(&rows).Error; err != nil {
				return nil, err
			}
			for _, row := range rows {
				chunks[row.Digest] = string(row.Body)
			}
		}
		for _, detail := range grouped {
			body, err := decodeLogRequest(string(detail.RequestBody), chunks)
			if err != nil {
				return nil, err
			}
			detail.RequestBody = LargeText(body)
			detail.RequestDay, detail.RequestUserID = nil, nil
		}
	}
	return result, nil
}
