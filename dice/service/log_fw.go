package service

import (
	"errors"
	"strings"
	"time"

	"github.com/pilagod/gorm-cursor-paginator/v2/paginator"
	"gorm.io/gorm"

	"sealdice-core/model"
	"sealdice-core/utils/constant"
	"sealdice-core/utils/dboperator/engine"
)

// ForwardLogGroup keeps imported archives separate from regular logs with the same name.
func ForwardLogGroup(groupID string) string { return forwardLogPrefix + groupID }

const (
	forwardLogPrefix    = "LogFW-"
	forwardLogRecording = "recording"
)

func IsForwardLogGroup(groupID string) bool { return strings.HasPrefix(groupID, forwardLogPrefix) }

// Missing node timestamps are zero. Those nodes and nodes in the same second
// retain insertion order, even when they come from different forward messages.
func ForwardLogGetAllLines(op engine.DatabaseOperator, groupID, logName string) ([]*model.LogOneItem, error) {
	return logGetAllLines(op, groupID, logName, "time ASC, id ASC")
}

func ForwardLogGetExportCursorLines(op engine.DatabaseOperator, groupID, logName string, cursor paginator.Cursor) ([]model.LogOneItemParquet, paginator.Cursor, error) {
	return logGetExportCursorLines(op, groupID, logName, cursor, "Time", "ID")
}

// LegacyForwardLogSelection reads the selection saved by older versions of .logfw.
func LegacyForwardLogSelection(op engine.DatabaseOperator, groupID string) (uint64, bool, error) {
	var log model.LogInfo
	err := op.GetLogDB(constant.READ).Select("id", "extra").
		Where("group_id = ? AND extra IN ?", ForwardLogGroup(groupID), []string{forwardLogRecording, "paused"}).
		Limit(1).Find(&log).Error
	return log.ID, log.Extra != nil && *log.Extra == forwardLogRecording, err
}

// ResetForwardLog creates an archive or clears its existing contents in one transaction.
func ResetForwardLog(op engine.DatabaseOperator, groupID, name string) (uint64, error) {
	scope := ForwardLogGroup(groupID)
	var id uint64
	err := op.GetLogDB(constant.WRITE).Transaction(func(tx *gorm.DB) error {
		var err error
		id, err = getIDByGroupIDAndName(tx, scope, name)
		if errors.Is(err, ErrLogNotFound) {
			id, err = createLog(tx, scope, name, time.Now().Unix())
			return err
		}
		if err != nil {
			return err
		}
		if err := tx.Where("log_id = ?", id).Delete(&model.LogOneItem{}).Error; err != nil {
			return err
		}
		return tx.Model(&model.LogInfo{}).Where("id = ?", id).
			Updates(map[string]any{"size": 0, "upload_url": "", "upload_time": 0}).Error
	})
	return id, err
}

func ClearForwardLogs(op engine.DatabaseOperator, groupID string) error {
	scope := ForwardLogGroup(groupID)
	return op.GetLogDB(constant.WRITE).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("group_id = ?", scope).Delete(&model.LogOneItem{}).Error; err != nil {
			return err
		}
		return tx.Where("group_id = ?", scope).Delete(&model.LogInfo{}).Error
	})
}

// AppendForwardLog records a complete resource once, keeping the nodes' original timestamps.
func AppendForwardLog(op engine.DatabaseOperator, log *model.LogInfo, resourceID string, items []model.LogOneItem) error {
	return op.GetLogDB(constant.WRITE).Transaction(func(tx *gorm.DB) error {
		var seen int64
		if err := tx.Model(&model.LogOneItem{}).Where("log_id = ? AND raw_msg_id = ?", log.ID, resourceID).
			Count(&seen).Error; err != nil || seen != 0 {
			return err
		}
		update := tx.Model(&model.LogInfo{}).Where("id = ? AND group_id = ?", log.ID, log.GroupID).
			Updates(map[string]any{"updated_at": time.Now().Unix(), "upload_time": 0, "size": gorm.Expr("COALESCE(size, 0) + ?", len(items))})
		if update.Error != nil {
			return update.Error
		}
		if update.RowsAffected == 0 {
			return ErrLogNotFound
		}
		for i := range items {
			items[i].LogID = log.ID
			items[i].GroupID = log.GroupID
			items[i].RawMsgID = resourceID
		}
		return tx.CreateInBatches(&items, 50).Error
	})
}
