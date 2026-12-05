package service

import (
	"errors"
	"strings"
	"time"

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

// ForwardLogGetAllLines reads a stored forward log group in node insertion order.
func ForwardLogGetAllLines(op engine.DatabaseOperator, groupID, logName string) ([]*model.LogOneItem, error) {
	return logGetAllLines(op, groupID, logName, "id ASC")
}

// CurrentForwardLog returns nil if the conversation has no selected archive.
func CurrentForwardLog(op engine.DatabaseOperator, groupID string) (*model.LogInfo, bool, error) {
	var log model.LogInfo
	err := op.GetLogDB(constant.READ).Where("group_id = ? AND extra IS NOT NULL", ForwardLogGroup(groupID)).
		Limit(1).Find(&log).Error
	if err != nil || log.ID == 0 {
		return nil, false, err
	}
	return &log, *log.Extra == forwardLogRecording, nil
}

func StartForwardLog(op engine.DatabaseOperator, groupID, name string, fresh bool) error {
	scope := ForwardLogGroup(groupID)
	return op.GetLogDB(constant.WRITE).Transaction(func(tx *gorm.DB) error {
		id, err := getIDByGroupIDAndName(tx, scope, name)
		switch {
		case fresh && errors.Is(err, ErrLogNotFound):
			id, err = createLog(tx, scope, name, time.Now().Unix())
		case fresh && err == nil:
			if err = tx.Where("log_id = ?", id).Delete(&model.LogOneItem{}).Error; err == nil {
				err = tx.Model(&model.LogInfo{}).Where("id = ?", id).
					Updates(map[string]any{"size": 0, "upload_url": "", "upload_time": 0}).Error
			}
		}
		if err != nil {
			return err
		}
		if err := tx.Model(&model.LogInfo{}).Where("group_id = ? AND extra IS NOT NULL", scope).
			UpdateColumn("extra", nil).Error; err != nil {
			return err
		}
		return tx.Model(&model.LogInfo{}).Where("id = ?", id).UpdateColumn("extra", forwardLogRecording).Error
	})
}

func PauseForwardLog(op engine.DatabaseOperator, logID uint64) error {
	return op.GetLogDB(constant.WRITE).Model(&model.LogInfo{}).Where("id = ? AND extra = ?", logID, forwardLogRecording).
		UpdateColumn("extra", "paused").Error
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
