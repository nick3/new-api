package model

import (
	"context"
	"database/sql"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	logDetailCleanupInterval  = 6 * time.Hour
	logDetailCleanupBatchSize = 100
	logCleanupBatchTimeout    = 10 * time.Second
	logCleanupBatchDelay      = 100 * time.Millisecond
	logDetailCleanupTimeout   = 5 * time.Minute
	logDetailCleanupLockType  = "log_detail_retention"
)

var logDetailCleanupOnce sync.Once

func StartLogDetailRetentionCleaner() {
	if !common.IsMasterNode {
		return
	}
	logDetailCleanupOnce.Do(func() {
		go runLogDetailCleanupLoop(context.Background())
	})
}

func runLogDetailCleanupLoop(ctx context.Context) {
	// Keep large retention work off the startup path and stagger master nodes.
	timer := time.NewTimer(time.Minute + time.Duration(rand.IntN(240))*time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
	}
	pruneExpiredLogDetails(ctx)
	ticker := time.NewTicker(logDetailCleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pruneExpiredLogDetails(ctx)
		}
	}
}

func pruneExpiredLogDetails(parent context.Context) {
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		return
	}
	days := logDetailRetentionDays()
	if days <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(parent, logDetailCleanupTimeout)
	defer cancel()
	owner, err := GenerateSystemTaskID()
	if err != nil {
		logger.LogError(ctx, common.LogText("failed to create log detail cleanup lease owner: %s", err.Error()))
		return
	}
	acquired, err := acquireLogDetailCleanupLease(ctx, owner)
	if err != nil {
		logger.LogError(ctx, common.LogText("failed to acquire log detail cleanup lease: %s", err.Error()))
		return
	}
	if !acquired {
		return
	}
	defer func() {
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), logCleanupBatchTimeout)
		defer releaseCancel()
		if err := DB.WithContext(releaseCtx).
			Where("type = ? AND task_id = ?", logDetailCleanupLockType, owner).
			Delete(&SystemTaskLock{}).Error; err != nil {
			logger.LogError(releaseCtx, common.LogText("failed to release log detail cleanup lease: %s", err.Error()))
		}
	}()

	cutoff := time.Now().AddDate(0, 0, -days).Unix()
	var totalDeleted int64
	// Leave part of the lease for reclaiming old chunks even if a backlog of
	// legacy full-body rows exhausts the detail deletion budget.
	detailCtx, stopDetails := context.WithTimeout(ctx, logDetailCleanupTimeout*4/5)
	defer stopDetails()
	batchSize := 4
	for detailCtx.Err() == nil {
		start := time.Now()
		deleted, err := deleteExpiredLogDetailBatch(detailCtx, cutoff, batchSize)
		if err != nil {
			// A batch of large legacy requests can time out repeatedly at the
			// head of the queue. Retry the same cutoff in a smaller transaction.
			if batchSize > 1 && detailCtx.Err() == nil && time.Since(start) >= logCleanupBatchTimeout*4/5 {
				batchSize = max(1, batchSize/2)
				if WaitLogCleanupBatch(detailCtx) == nil {
					continue
				}
			}
			logger.LogError(ctx, common.LogText("failed to prune log detail records: %s", err.Error()))
			break
		}
		totalDeleted += deleted
		if deleted < int64(batchSize) {
			break
		}
		switch elapsed := time.Since(start); {
		case elapsed < 250*time.Millisecond:
			batchSize = min(logDetailCleanupBatchSize, batchSize*2)
		case elapsed > time.Second:
			batchSize = max(1, batchSize/2)
		}
		if err := WaitLogCleanupBatch(detailCtx); err != nil {
			break
		}
	}
	if totalDeleted > 0 {
		logger.LogInfo(ctx, common.LogText("pruned %d log detail records older than %d days", totalDeleted, days))
	}
	for ctx.Err() == nil {
		// At most 2 MiB of chunk payload per transaction at 256 KiB/chunk.
		deleted, err := deleteExpiredLogRequestChunkBatch(ctx, cutoff, 8)
		if err != nil {
			logger.LogError(ctx, common.LogText("failed to prune request log chunks: %s", err.Error()))
			break
		}
		if deleted == 0 || WaitLogCleanupBatch(ctx) != nil {
			break
		}
	}
}

func deleteExpiredLogRequestChunkBatch(ctx context.Context, cutoff int64, limit int) (int64, error) {
	if cutoff <= 0 || limit <= 0 {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, logCleanupBatchTimeout)
	defer cancel()
	db := LOG_DB.WithContext(ctx)
	// A day remains eligible for reuse until the entire UTC day is expired.
	// The indexed anti-join skips buckets still referenced by a manifest.
	bucket := LogRequestBucket{}
	candidates := db.Where("bucket_day < ?", cutoff/86400).
		Where("NOT EXISTS (?)", db.Model(&LogDetail{}).Select("1").
			Where("request_day = log_request_buckets.bucket_day AND request_user_id = log_request_buckets.user_id")).
		Order("bucket_day, user_id").Limit(1).Find(&bucket)
	if candidates.Error != nil || candidates.RowsAffected == 0 {
		return 0, candidates.Error
	}
	var deleted int64
	var txOptions *sql.TxOptions
	if db.Dialector.Name() == "postgres" {
		// After waiting for a writer's shared lock we must see its newly
		// committed manifest, even on servers configured for repeatable read.
		txOptions = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		found, err := lockExistingLogRequestBucket(tx, bucket.BucketDay, bucket.UserID)
		if err != nil || !found {
			return err
		}
		// A writer may have committed since discovery. Check under the same
		// fence used to publish manifests, before fetching any chunk payload.
		var detailID int
		refs := tx.Model(&LogDetail{}).Select("log_id").
			Where("request_day = ? AND request_user_id = ?", bucket.BucketDay, bucket.UserID).Limit(1).Scan(&detailID)
		if refs.Error != nil || refs.RowsAffected > 0 {
			return refs.Error
		}
		limit = min(limit, 100)
		scope := "bucket_day = ? AND user_id = ?"
		var keys []string
		if err := tx.Model(&LogRequestChunk{}).Where(scope, bucket.BucketDay, bucket.UserID).
			Order("digest").Limit(limit+1).Pluck("digest", &keys).Error; err != nil {
			return err
		}
		if len(keys) > 0 {
			res := tx.Where(scope, bucket.BucketDay, bucket.UserID).
				Where("digest IN ?", keys[:min(len(keys), limit)]).Delete(&LogRequestChunk{})
			if res.Error != nil {
				return res.Error
			}
			deleted = res.RowsAffected
		}
		if len(keys) <= limit {
			return tx.Where(scope, bucket.BucketDay, bucket.UserID).Delete(&LogRequestBucket{}).Error
		}
		return nil
	}, txOptions)
	return deleted, err
}

func acquireLogDetailCleanupLease(ctx context.Context, owner string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, logCleanupBatchTimeout)
	defer cancel()
	now := time.Now().Unix()
	// The lease outlives the bounded pass; no other master may take it while
	// that pass is running. Reuse the existing primary-database lease table.
	lock := &SystemTaskLock{
		Type: logDetailCleanupLockType, TaskID: owner, LockedBy: owner,
		LockedUntil: now + int64((logDetailCleanupTimeout+time.Minute)/time.Second),
		UpdatedAt:   now,
	}
	db := DB.WithContext(ctx)
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(lock).Error; err != nil {
		return false, err
	}
	if err := db.Model(&SystemTaskLock{}).
		Where("type = ? AND locked_until < ?", logDetailCleanupLockType, now).
		Updates(map[string]any{
			"task_id": owner, "locked_by": owner,
			"locked_until": lock.LockedUntil, "updated_at": now,
		}).Error; err != nil {
		return false, err
	}
	// Do not infer ownership from upsert RowsAffected: MySQL's found-rows
	// setting can report a matched row even when the conflicting lease won.
	var held SystemTaskLock
	if err := db.Where("type = ?", logDetailCleanupLockType).Take(&held).Error; err != nil {
		return false, err
	}
	return held.TaskID == owner, nil
}

func deleteExpiredLogDetailBatch(ctx context.Context, cutoff int64, limit int) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, logCleanupBatchTimeout)
	defer cancel()
	if limit <= 0 {
		limit = logDetailCleanupBatchSize
	}
	limit = min(limit, 1000)
	var ids []int
	if err := LOG_DB.WithContext(ctx).Model(&LogDetail{}).
		Where("created_at < ?", cutoff).Order("created_at ASC, log_id ASC").
		Limit(limit).Pluck("log_id", &ids).Error; err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	result := LOG_DB.WithContext(ctx).
		Where("log_id IN ? AND created_at < ?", ids, cutoff).Delete(&LogDetail{})
	return result.RowsAffected, result.Error
}

// WaitLogCleanupBatch throttles manual and automatic cleanup alike.
func WaitLogCleanupBatch(ctx context.Context) error {
	timer := time.NewTimer(logCleanupBatchDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
