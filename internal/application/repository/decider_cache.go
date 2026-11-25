package repository

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type deciderCacheRepository struct {
	db *gorm.DB
}

// NewDeciderCacheRepository creates the L2 decider cache repository.
func NewDeciderCacheRepository(db *gorm.DB) interfaces.DeciderCacheRepository {
	return &deciderCacheRepository{db: db}
}

func (r *deciderCacheRepository) GetMany(
	ctx context.Context, kind string, keys []string, now time.Time,
) (map[string]string, error) {
	out := make(map[string]string, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	var rows []types.DeciderCacheEntry
	if err := r.db.WithContext(ctx).
		Select("cache_key", "payload").
		Where("cache_kind = ? AND cache_key IN ? AND expires_at > ?", kind, keys, now).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.CacheKey] = row.Payload
	}
	return out, nil
}

func (r *deciderCacheRepository) PutMany(
	ctx context.Context, entries []*types.DeciderCacheEntry,
) error {
	if len(entries) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "cache_kind"}, {Name: "cache_key"}},
		DoUpdates: clause.AssignmentColumns([]string{"payload", "expires_at", "updated_at"}),
	}).Create(&entries).Error
}

func (r *deciderCacheRepository) DeleteExpired(
	ctx context.Context, before time.Time, limit int,
) (int64, error) {
	if limit <= 0 {
		limit = 1000
	}
	var ids []int64
	if err := r.db.WithContext(ctx).
		Model(&types.DeciderCacheEntry{}).
		Where("expires_at <= ?", before).
		Order("id").
		Limit(limit).
		Pluck("id", &ids).Error; err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	res := r.db.WithContext(ctx).Where("id IN ?", ids).Delete(&types.DeciderCacheEntry{})
	return res.RowsAffected, res.Error
}
