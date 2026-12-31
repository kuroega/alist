package db

import (
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/pkg/errors"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// mediaMetadataBatch stays well below every database's limit on query parameters.
const mediaMetadataBatch = 200

// GetMediaMetadata returns the stored entries among ids.
func GetMediaMetadata(ids []string) ([]model.MediaMetadata, error) {
	entries := make([]model.MediaMetadata, 0, len(ids))
	for start := 0; start < len(ids); start += mediaMetadataBatch {
		var batch []model.MediaMetadata
		if err := db.Where("id IN ?", ids[start:min(start+mediaMetadataBatch, len(ids))]).Find(&batch).Error; err != nil {
			return nil, errors.WithStack(err)
		}
		entries = append(entries, batch...)
	}
	return entries, nil
}

// SaveMediaMetadata stores the entries, replacing those with the same ID.
func SaveMediaMetadata(entries []model.MediaMetadata) error {
	if len(entries) == 0 {
		return nil
	}
	return errors.WithStack(db.Clauses(clause.OnConflict{UpdateAll: true}).CreateInBatches(entries, mediaMetadataBatch).Error)
}

// ClearMediaMetadata removes every entry and returns how many there were.
func ClearMediaMetadata() (int64, error) {
	result := db.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&model.MediaMetadata{})
	return result.RowsAffected, errors.WithStack(result.Error)
}
