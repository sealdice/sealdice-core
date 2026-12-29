package service_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/pilagod/gorm-cursor-paginator/v2/paginator"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"sealdice-core/dice/service"
	"sealdice-core/model"
	"sealdice-core/utils/constant"
)

type logInfoTestOperator struct {
	db     *gorm.DB
	dbType string
}

func (o *logInfoTestOperator) Init(_ context.Context) error           { return nil }
func (o *logInfoTestOperator) Type() string                           { return o.dbType }
func (o *logInfoTestOperator) DBCheck()                               {}
func (o *logInfoTestOperator) GetDataDB(_ constant.DBMode) *gorm.DB   { return o.db }
func (o *logInfoTestOperator) GetLogDB(_ constant.DBMode) *gorm.DB    { return o.db }
func (o *logInfoTestOperator) GetCensorDB(_ constant.DBMode) *gorm.DB { return o.db }
func (o *logInfoTestOperator) Close()                                 {}

func TestLogLineQueryOrder(t *testing.T) {
	db := newLogInfoTestDB(t)
	op := &logInfoTestOperator{db: db, dbType: constant.SQLITE}
	groupID := service.ForwardLogGroup("QQ-Group:1001")
	logID, err := service.LogGetOrCreate(op, groupID, "log")
	if err != nil {
		t.Fatal(err)
	}
	// Cross the 4,000-row export boundary inside a timestamp shared by many nodes.
	items := make([]model.LogOneItem, 4003)
	for i := range items {
		items[i] = model.LogOneItem{LogID: logID, Time: 10}
	}
	items[0].Time = 20
	items[1].Time = 0
	items[3].Time = 0
	if createErr := db.CreateInBatches(items, 50).Error; createErr != nil {
		t.Fatal(createErr)
	}
	forward, err := service.ForwardLogGetAllLines(op, groupID, "log")
	if err != nil || len(forward) != len(items) {
		t.Fatalf("got %d forward lines, err %v", len(forward), err)
	}
	for i := 1; i < len(forward); i++ {
		prev, next := forward[i-1], forward[i]
		if prev.Time > next.Time || (prev.Time == next.Time && prev.ID >= next.ID) {
			t.Fatalf("out of order at row %d: (%d, %d) then (%d, %d)", i, prev.Time, prev.ID, next.Time, next.ID)
		}
	}
	read := 0
	cursor := paginator.Cursor{}
	for {
		page, next, pageErr := service.ForwardLogGetExportCursorLines(op, groupID, "log", cursor)
		if pageErr != nil {
			t.Fatal(pageErr)
		}
		for _, row := range page {
			if read >= len(forward) || row.ID != forward[read].ID {
				t.Fatalf("export order differs at row %d", read)
			}
			read++
		}
		if next.After == nil {
			break
		}
		cursor.After = next.After
	}
	if read != len(forward) {
		t.Fatalf("exported %d of %d lines", read, len(forward))
	}
}

func TestLogGetInfoUsesSQLiteSequenceForRows(t *testing.T) {
	db := newLogInfoTestDB(t)
	seedLogInfoTestDB(t, db)

	if err := db.Exec("UPDATE sqlite_sequence SET seq = ? WHERE name = ?", 99, "logs").Error; err != nil {
		t.Fatalf("update logs sqlite sequence: %v", err)
	}
	if err := db.Exec("UPDATE sqlite_sequence SET seq = ? WHERE name = ?", 123, "log_items").Error; err != nil {
		t.Fatalf("update log_items sqlite sequence: %v", err)
	}

	got, err := service.LogGetInfo(&logInfoTestOperator{db: db, dbType: constant.SQLITE})
	if err != nil {
		t.Fatalf("LogGetInfo() error = %v", err)
	}

	want := []int{3, 4, 99, 123}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LogGetInfo() = %v, want %v", got, want)
	}
}

func TestLogGetInfoFallsBackToMaxIDWhenSQLiteSequenceMissing(t *testing.T) {
	db := newLogInfoTestDB(t)
	seedLogInfoTestDB(t, db)

	if err := db.Exec("DELETE FROM sqlite_sequence WHERE name IN (?, ?)", "logs", "log_items").Error; err != nil {
		t.Fatalf("delete sqlite sequence: %v", err)
	}

	got, err := service.LogGetInfo(&logInfoTestOperator{db: db, dbType: constant.SQLITE})
	if err != nil {
		t.Fatalf("LogGetInfo() error = %v", err)
	}

	want := []int{3, 4, 3, 4}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LogGetInfo() = %v, want %v", got, want)
	}
}

func TestLogGetInfoUsesMySQLTableRows(t *testing.T) {
	op, mock := newLogInfoMySQLTestOperator(t)
	maxLogIDQuery := regexp.QuoteMeta("SELECT MAX(id) FROM `logs`")
	maxItemIDQuery := regexp.QuoteMeta("SELECT MAX(id) FROM `log_items`")
	tableRowsQuery := regexp.QuoteMeta("SELECT TABLE_ROWS FROM information_schema.tables WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?")

	mock.ExpectQuery(maxLogIDQuery).WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(3))
	mock.ExpectQuery(tableRowsQuery).WithArgs("logs").WillReturnRows(sqlmock.NewRows([]string{"TABLE_ROWS"}).AddRow(88))
	mock.ExpectQuery(maxItemIDQuery).WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(4))
	mock.ExpectQuery(tableRowsQuery).WithArgs("log_items").WillReturnRows(sqlmock.NewRows([]string{"TABLE_ROWS"}).AddRow(99))

	got, err := service.LogGetInfo(op)
	if err != nil {
		t.Fatalf("LogGetInfo() error = %v", err)
	}

	want := []int{3, 4, 88, 99}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LogGetInfo() = %v, want %v", got, want)
	}
}

func TestLogGetInfoUsesPostgreSQLTableRows(t *testing.T) {
	op, mock := newLogInfoPostgreSQLTestOperator(t)
	maxLogIDQuery := regexp.QuoteMeta(`SELECT MAX(id) FROM "logs"`)
	maxItemIDQuery := regexp.QuoteMeta(`SELECT MAX(id) FROM "log_items"`)
	tableRowsQuery := regexp.QuoteMeta("SELECT reltuples::BIGINT FROM pg_class WHERE oid = $1::regclass")

	mock.ExpectQuery(maxLogIDQuery).WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(3))
	mock.ExpectQuery(tableRowsQuery).WithArgs("logs").WillReturnRows(sqlmock.NewRows([]string{"reltuples"}).AddRow(88))
	mock.ExpectQuery(maxItemIDQuery).WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(4))
	mock.ExpectQuery(tableRowsQuery).WithArgs("log_items").WillReturnRows(sqlmock.NewRows([]string{"reltuples"}).AddRow(99))

	got, err := service.LogGetInfo(op)
	if err != nil {
		t.Fatalf("LogGetInfo() error = %v", err)
	}

	want := []int{3, 4, 88, 99}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LogGetInfo() = %v, want %v", got, want)
	}
}

func TestLogGetInfoFallsBackToMaxIDWhenMetadataUnavailable(t *testing.T) {
	for _, dbType := range []string{constant.MYSQL, constant.POSTGRESQL, "pgsql"} {
		t.Run(dbType, func(t *testing.T) {
			db := newLogInfoTestDB(t)
			seedLogInfoTestDB(t, db)

			got, err := service.LogGetInfo(&logInfoTestOperator{db: db, dbType: dbType})
			if err != nil {
				t.Fatalf("LogGetInfo() error = %v", err)
			}

			want := []int{3, 4, 3, 4}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("LogGetInfo() = %v, want %v", got, want)
			}
		})
	}
}

func newLogInfoTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	dbPath := filepath.ToSlash(filepath.Join(t.TempDir(), "log-info.db"))
	db, err := openLogInfoTestDB(dbPath)
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	if migrateErr := db.AutoMigrate(&model.LogInfo{}, &model.LogOneItem{}); migrateErr != nil {
		t.Fatalf("migrate log tables: %v", migrateErr)
	}
	sqlDB, dbErr := db.DB()
	if dbErr != nil {
		t.Fatalf("get sql db: %v", dbErr)
	}
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})
	return db
}

func newLogInfoMySQLTestOperator(t *testing.T) (*logInfoTestOperator, sqlmock.Sqlmock) {
	t.Helper()

	sqlDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("create sqlmock: %v", err)
	}
	t.Cleanup(func() {
		if expectErr := mock.ExpectationsWereMet(); expectErr != nil {
			t.Errorf("unmet sql expectations: %v", expectErr)
		}
		_ = sqlDB.Close()
	})

	db, err := gorm.Open(mysql.New(mysql.Config{
		Conn:                      sqlDB,
		SkipInitializeWithVersion: true,
	}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("open mysql mock db: %v", err)
	}
	return &logInfoTestOperator{db: db, dbType: constant.MYSQL}, mock
}

func newLogInfoPostgreSQLTestOperator(t *testing.T) (*logInfoTestOperator, sqlmock.Sqlmock) {
	t.Helper()

	sqlDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("create sqlmock: %v", err)
	}
	t.Cleanup(func() {
		if expectErr := mock.ExpectationsWereMet(); expectErr != nil {
			t.Errorf("unmet sql expectations: %v", expectErr)
		}
		_ = sqlDB.Close()
	})

	db, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 sqlDB,
		PreferSimpleProtocol: true,
	}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("open postgresql mock db: %v", err)
	}
	return &logInfoTestOperator{db: db, dbType: constant.POSTGRESQL}, mock
}

func seedLogInfoTestDB(t *testing.T, db *gorm.DB) {
	t.Helper()

	for i := 1; i <= 3; i++ {
		info := &model.LogInfo{
			Name:      fmt.Sprintf("log-%d", i),
			GroupID:   "group",
			CreatedAt: int64(i),
			UpdatedAt: int64(i),
		}
		if err := db.Create(info).Error; err != nil {
			t.Fatalf("create log info %d: %v", i, err)
		}
	}
	for i := 1; i <= 4; i++ {
		item := &model.LogOneItem{
			LogID:    1,
			GroupID:  "group",
			Nickname: fmt.Sprintf("nick-%d", i),
			Time:     int64(i),
			Message:  fmt.Sprintf("message-%d", i),
		}
		if err := db.Create(item).Error; err != nil {
			t.Fatalf("create log item %d: %v", i, err)
		}
	}
	if err := db.Where("id = ?", 2).Delete(&model.LogInfo{}).Error; err != nil {
		t.Fatalf("delete log info gap: %v", err)
	}
	if err := db.Where("id = ?", 2).Delete(&model.LogOneItem{}).Error; err != nil {
		t.Fatalf("delete log item gap: %v", err)
	}
}

func TestLogGetUploadInfoReturnsNotFoundWhenLogMissing(t *testing.T) {
	db := newLogInfoTestDB(t)
	op := &logInfoTestOperator{db: db, dbType: constant.SQLITE}

	uploadURL, uploadTime, updatedAt, err := service.LogGetUploadInfo(op, "QQ-Group:upload-missing", "missing-log")
	if !errors.Is(err, service.ErrLogNotFound) {
		t.Fatalf("LogGetUploadInfo() error = %v, want %v", err, service.ErrLogNotFound)
	}
	if updatedAt != 0 {
		t.Fatalf("LogGetUploadInfo() updatedAt = %d, want 0", updatedAt)
	}
	if uploadURL != "" {
		t.Fatalf("LogGetUploadInfo() uploadURL = %q, want empty string", uploadURL)
	}
	if uploadTime != 0 {
		t.Fatalf("LogGetUploadInfo() uploadTime = %d, want 0", uploadTime)
	}
}

func TestLogSetUploadInfoReturnsNotFoundWhenLogMissing(t *testing.T) {
	db := newLogInfoTestDB(t)
	op := &logInfoTestOperator{db: db, dbType: constant.SQLITE}

	err := service.LogSetUploadInfo(op, "QQ-Group:upload-missing", "missing-log", "https://example.com/log")
	if !errors.Is(err, service.ErrLogNotFound) {
		t.Fatalf("LogSetUploadInfo() error = %v, want %v", err, service.ErrLogNotFound)
	}

	var count int64
	if err := db.Model(&model.LogInfo{}).
		Where("group_id = ? AND name = ?", "QQ-Group:upload-missing", "missing-log").
		Count(&count).Error; err != nil {
		t.Fatalf("count missing log rows: %v", err)
	}
	if count != 0 {
		t.Fatalf("missing log row count = %d, want 0", count)
	}
}

func TestLogSetUploadInfoDoesNotChangeUpdatedAt(t *testing.T) {
	db := newLogInfoTestDB(t)
	op := &logInfoTestOperator{db: db, dbType: constant.SQLITE}

	const (
		groupID   = "QQ-Group:upload-existing"
		logName   = "upload-log"
		createdAt = int64(111)
		updatedAt = int64(222)
		uploadURL = "https://example.com/log"
	)

	if err := db.Create(&model.LogInfo{
		Name:      logName,
		GroupID:   groupID,
		CreatedAt: createdAt,
		UpdatedAt: updatedAt,
	}).Error; err != nil {
		t.Fatalf("create log info: %v", err)
	}

	if err := service.LogSetUploadInfo(op, groupID, logName, uploadURL); err != nil {
		t.Fatalf("LogSetUploadInfo() error = %v", err)
	}

	var got model.LogInfo
	if err := db.Where("group_id = ? AND name = ?", groupID, logName).Take(&got).Error; err != nil {
		t.Fatalf("load updated log info: %v", err)
	}
	if got.UpdatedAt != updatedAt {
		t.Fatalf("updated_at = %d, want %d", got.UpdatedAt, updatedAt)
	}
	if got.UploadURL != uploadURL {
		t.Fatalf("upload_url = %q, want %q", got.UploadURL, uploadURL)
	}
	if got.UploadTime == 0 {
		t.Fatal("upload_time = 0, want non-zero")
	}
}

func TestLogGetOrCreateReturnsStableID(t *testing.T) {
	db := newLogInfoTestDB(t)
	op := &logInfoTestOperator{db: db, dbType: constant.SQLITE}

	firstID, err := service.LogGetOrCreate(op, "QQ-Group:1001", "first-log")
	if err != nil {
		t.Fatalf("LogGetOrCreate() first error = %v", err)
	}
	if firstID == 0 {
		t.Fatal("LogGetOrCreate() returned zero id")
	}

	secondID, err := service.LogGetOrCreate(op, "QQ-Group:1001", "first-log")
	if err != nil {
		t.Fatalf("LogGetOrCreate() second error = %v", err)
	}
	if secondID != firstID {
		t.Fatalf("LogGetOrCreate() second id = %d, want %d", secondID, firstID)
	}
}

func TestLogAppendByIDAndDeleteByRawMsgIDOperateOnOriginalLog(t *testing.T) {
	db := newLogInfoTestDB(t)
	op := &logInfoTestOperator{db: db, dbType: constant.SQLITE}
	groupID := "QQ-Group:1002"

	logIDA, err := service.LogGetOrCreate(op, groupID, "log-a")
	if err != nil {
		t.Fatalf("LogGetOrCreate(log-a): %v", err)
	}
	logIDB, err := service.LogGetOrCreate(op, groupID, "log-b")
	if err != nil {
		t.Fatalf("LogGetOrCreate(log-b): %v", err)
	}

	if !service.LogAppendByID(op, logIDA, groupID, &model.LogOneItem{
		Nickname: "tester-a",
		IMUserID: "user-a",
		Message:  "message-a",
		RawMsgID: "raw-a",
	}) {
		t.Fatal("LogAppendByID(log-a) failed")
	}
	if !service.LogAppendByID(op, logIDB, groupID, &model.LogOneItem{
		Nickname: "tester-b",
		IMUserID: "user-b",
		Message:  "message-b",
		RawMsgID: "raw-b",
	}) {
		t.Fatal("LogAppendByID(log-b) failed")
	}

	err = service.LogMarkDeleteByRawMsgID(op, groupID, "raw-a")
	if err != nil {
		t.Fatalf("LogMarkDeleteByRawMsgID(): %v", err)
	}

	linesA, err := service.LogGetAllLines(op, groupID, "log-a")
	if err != nil {
		t.Fatalf("LogGetAllLines(log-a): %v", err)
	}
	if len(linesA) != 0 {
		t.Fatalf("len(log-a lines) = %d, want 0", len(linesA))
	}

	linesB, err := service.LogGetAllLines(op, groupID, "log-b")
	if err != nil {
		t.Fatalf("LogGetAllLines(log-b): %v", err)
	}
	if len(linesB) != 1 {
		t.Fatalf("len(log-b lines) = %d, want 1", len(linesB))
	}
}

func TestLogEditByRawMsgIDUpdatesOriginalMessage(t *testing.T) {
	db := newLogInfoTestDB(t)
	op := &logInfoTestOperator{db: db, dbType: constant.SQLITE}
	groupID := "QQ-Group:1003"

	logIDA, err := service.LogGetOrCreate(op, groupID, "log-a")
	if err != nil {
		t.Fatalf("LogGetOrCreate(log-a): %v", err)
	}
	logIDB, err := service.LogGetOrCreate(op, groupID, "log-b")
	if err != nil {
		t.Fatalf("LogGetOrCreate(log-b): %v", err)
	}

	if !service.LogAppendByID(op, logIDA, groupID, &model.LogOneItem{
		Nickname: "tester-a",
		IMUserID: "user-a",
		Message:  "before-a",
		RawMsgID: "raw-a",
	}) {
		t.Fatal("LogAppendByID(log-a) failed")
	}
	if !service.LogAppendByID(op, logIDB, groupID, &model.LogOneItem{
		Nickname: "tester-b",
		IMUserID: "user-b",
		Message:  "before-b",
		RawMsgID: "raw-b",
	}) {
		t.Fatal("LogAppendByID(log-b) failed")
	}

	err = service.LogEditByRawMsgID(op, groupID, "after-a", "raw-a")
	if err != nil {
		t.Fatalf("LogEditByRawMsgID(): %v", err)
	}

	linesA, err := service.LogGetAllLines(op, groupID, "log-a")
	if err != nil {
		t.Fatalf("LogGetAllLines(log-a): %v", err)
	}
	if len(linesA) != 1 {
		t.Fatalf("len(log-a lines) = %d, want 1", len(linesA))
	}
	if linesA[0].Message != "after-a" {
		t.Fatalf("log-a message = %q, want %q", linesA[0].Message, "after-a")
	}

	linesB, err := service.LogGetAllLines(op, groupID, "log-b")
	if err != nil {
		t.Fatalf("LogGetAllLines(log-b): %v", err)
	}
	if len(linesB) != 1 {
		t.Fatalf("len(log-b lines) = %d, want 1", len(linesB))
	}
	if linesB[0].Message != "before-b" {
		t.Fatalf("log-b message = %q, want %q", linesB[0].Message, "before-b")
	}
}

func TestLogEditByRawMsgIDUpdatesAllDuplicatesInGroup(t *testing.T) {
	db := newLogInfoTestDB(t)
	op := &logInfoTestOperator{db: db, dbType: constant.SQLITE}
	groupID := "QQ-Group:1004"

	logIDA, err := service.LogGetOrCreate(op, groupID, "log-a")
	if err != nil {
		t.Fatalf("LogGetOrCreate(log-a): %v", err)
	}
	logIDB, err := service.LogGetOrCreate(op, groupID, "log-b")
	if err != nil {
		t.Fatalf("LogGetOrCreate(log-b): %v", err)
	}

	const sharedRawID = "raw-shared"
	if !service.LogAppendByID(op, logIDA, groupID, &model.LogOneItem{
		Nickname: "tester-a",
		IMUserID: "user-a",
		Message:  "before-a",
		RawMsgID: sharedRawID,
	}) {
		t.Fatal("LogAppendByID(log-a) failed")
	}
	if !service.LogAppendByID(op, logIDB, groupID, &model.LogOneItem{
		Nickname: "tester-b",
		IMUserID: "user-b",
		Message:  "before-b",
		RawMsgID: sharedRawID,
	}) {
		t.Fatal("LogAppendByID(log-b) failed")
	}

	err = service.LogEditByRawMsgID(op, groupID, "after-both", sharedRawID)
	if err != nil {
		t.Fatalf("LogEditByRawMsgID(): %v", err)
	}

	// 同群内同一 raw_msg_id 视为同一消息的重复记录，两处都应被更新
	linesA, err := service.LogGetAllLines(op, groupID, "log-a")
	if err != nil {
		t.Fatalf("LogGetAllLines(log-a): %v", err)
	}
	if len(linesA) != 1 || linesA[0].Message != "after-both" {
		t.Fatalf("log-a lines = %v, want single line %q", linesA, "after-both")
	}

	linesB, err := service.LogGetAllLines(op, groupID, "log-b")
	if err != nil {
		t.Fatalf("LogGetAllLines(log-b): %v", err)
	}
	if len(linesB) != 1 || linesB[0].Message != "after-both" {
		t.Fatalf("log-b lines = %v, want single line %q", linesB, "after-both")
	}
}

func logTestSize(t *testing.T, db *gorm.DB, logID uint64) int {
	t.Helper()

	var size int
	if err := db.Model(&model.LogInfo{}).
		Select("COALESCE(size, 0)").
		Where("id = ?", logID).
		Scan(&size).Error; err != nil {
		t.Fatalf("scan logs.size(log %d): %v", logID, err)
	}
	return size
}

func TestLogMarkDeleteByRawMsgIDDeletesAllDuplicatesAndUpdatesSizes(t *testing.T) {
	db := newLogInfoTestDB(t)
	op := &logInfoTestOperator{db: db, dbType: constant.SQLITE}
	groupID := "QQ-Group:1005"

	logIDA, err := service.LogGetOrCreate(op, groupID, "log-a")
	if err != nil {
		t.Fatalf("LogGetOrCreate(log-a): %v", err)
	}
	logIDB, err := service.LogGetOrCreate(op, groupID, "log-b")
	if err != nil {
		t.Fatalf("LogGetOrCreate(log-b): %v", err)
	}

	const sharedRawID = "raw-shared"
	if !service.LogAppendByID(op, logIDA, groupID, &model.LogOneItem{
		Nickname: "tester-a",
		IMUserID: "user-a",
		Message:  "shared-in-a",
		RawMsgID: sharedRawID,
	}) {
		t.Fatal("LogAppendByID(log-a shared) failed")
	}
	if !service.LogAppendByID(op, logIDA, groupID, &model.LogOneItem{
		Nickname: "tester-a",
		IMUserID: "user-a",
		Message:  "keep-in-a",
		RawMsgID: "raw-keep",
	}) {
		t.Fatal("LogAppendByID(log-a keep) failed")
	}
	if !service.LogAppendByID(op, logIDB, groupID, &model.LogOneItem{
		Nickname: "tester-b",
		IMUserID: "user-b",
		Message:  "shared-in-b",
		RawMsgID: sharedRawID,
	}) {
		t.Fatal("LogAppendByID(log-b shared) failed")
	}

	if got := logTestSize(t, db, logIDA); got != 2 {
		t.Fatalf("log-a size = %d, want 2", got)
	}
	if got := logTestSize(t, db, logIDB); got != 1 {
		t.Fatalf("log-b size = %d, want 1", got)
	}

	if delErr := service.LogMarkDeleteByRawMsgID(op, groupID, sharedRawID); delErr != nil {
		t.Fatalf("LogMarkDeleteByRawMsgID(): %v", delErr)
	}

	linesA, err := service.LogGetAllLines(op, groupID, "log-a")
	if err != nil {
		t.Fatalf("LogGetAllLines(log-a): %v", err)
	}
	if len(linesA) != 1 || linesA[0].Message != "keep-in-a" {
		t.Fatalf("log-a lines = %v, want only %q", linesA, "keep-in-a")
	}

	linesB, err := service.LogGetAllLines(op, groupID, "log-b")
	if err != nil {
		t.Fatalf("LogGetAllLines(log-b): %v", err)
	}
	if len(linesB) != 0 {
		t.Fatalf("len(log-b lines) = %d, want 0", len(linesB))
	}

	if got := logTestSize(t, db, logIDA); got != 1 {
		t.Fatalf("log-a size = %d, want 1", got)
	}
	if got := logTestSize(t, db, logIDB); got != 0 {
		t.Fatalf("log-b size = %d, want 0", got)
	}

	// 重复撤回应幂等，不再扣减 size
	if delErr := service.LogMarkDeleteByRawMsgID(op, groupID, sharedRawID); delErr != nil {
		t.Fatalf("second LogMarkDeleteByRawMsgID(): %v", delErr)
	}
	if got := logTestSize(t, db, logIDA); got != 1 {
		t.Fatalf("log-a size after second delete = %d, want 1", got)
	}
	if got := logTestSize(t, db, logIDB); got != 0 {
		t.Fatalf("log-b size after second delete = %d, want 0", got)
	}
}

func TestLogMarkDeleteByRawMsgIDIgnoresMissingAndEmptyRawID(t *testing.T) {
	db := newLogInfoTestDB(t)
	op := &logInfoTestOperator{db: db, dbType: constant.SQLITE}
	groupID := "QQ-Group:1006"

	logID, err := service.LogGetOrCreate(op, groupID, "log-a")
	if err != nil {
		t.Fatalf("LogGetOrCreate(log-a): %v", err)
	}
	if !service.LogAppendByID(op, logID, groupID, &model.LogOneItem{
		Nickname: "tester-a",
		IMUserID: "user-a",
		Message:  "message-a",
		RawMsgID: "raw-a",
	}) {
		t.Fatal("LogAppendByID(log-a) failed")
	}

	for _, rawID := range []interface{}{"raw-none", nil, ""} {
		if delErr := service.LogMarkDeleteByRawMsgID(op, groupID, rawID); delErr != nil {
			t.Fatalf("LogMarkDeleteByRawMsgID(%v): %v", rawID, delErr)
		}
	}

	lines, err := service.LogGetAllLines(op, groupID, "log-a")
	if err != nil {
		t.Fatalf("LogGetAllLines(log-a): %v", err)
	}
	if len(lines) != 1 {
		t.Fatalf("len(log-a lines) = %d, want 1", len(lines))
	}
	if got := logTestSize(t, db, logID); got != 1 {
		t.Fatalf("log-a size = %d, want 1", got)
	}

	// 编辑路径同样跳过空 ID，不产生批量误改
	if editErr := service.LogEditByRawMsgID(op, groupID, "hacked", nil); editErr != nil {
		t.Fatalf("LogEditByRawMsgID(nil): %v", editErr)
	}
	lines, err = service.LogGetAllLines(op, groupID, "log-a")
	if err != nil {
		t.Fatalf("LogGetAllLines(log-a): %v", err)
	}
	if len(lines) != 1 || lines[0].Message != "message-a" {
		t.Fatalf("log-a lines = %v, want unchanged %q", lines, "message-a")
	}
}

func TestLogModelCreatesCompositeRawMsgIDIndexOnSQLite(t *testing.T) {
	db := newLogInfoTestDB(t)

	type sqliteIndexInfo struct {
		Name string `gorm:"column:name"`
		SQL  string `gorm:"column:sql"`
	}
	var indexes []sqliteIndexInfo
	if err := db.Raw("SELECT name, sql FROM sqlite_master WHERE type = 'index' AND tbl_name = 'log_items'").Scan(&indexes).Error; err != nil {
		t.Fatalf("query sqlite indexes: %v", err)
	}

	var found bool
	for _, idx := range indexes {
		if idx.Name != "idx_log_delete_by_id" {
			continue
		}
		found = true
		if !regexp.MustCompile("(?i)[(`]?group_id[)`]?,\\s*[(`]?raw_msg_id[)`]?,\\s*[(`]?id[)`]?").MatchString(idx.SQL) {
			t.Fatalf("idx_log_delete_by_id sql = %q, want composite (group_id, raw_msg_id, id)", idx.SQL)
		}
	}
	if !found {
		t.Fatal("expected idx_log_delete_by_id to exist on log_items")
	}
}
