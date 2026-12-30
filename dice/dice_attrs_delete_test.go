package dice //nolint:testpackage

import (
	"path/filepath"
	"testing"

	ds "github.com/sealdice/dicescript"
	"gorm.io/gorm"

	"sealdice-core/model"
	"sealdice-core/utils/constant"
)

func migrateAttrsTable(t *testing.T, db interface {
	GetDataDB(constant.DBMode) *gorm.DB
}) {
	t.Helper()
	if err := db.GetDataDB(constant.WRITE).AutoMigrate(&model.AttributesItemModel{}); err != nil {
		t.Fatalf("AutoMigrate AttributesItemModel: %v", err)
	}
}

func TestAttributesItemDeleteMarksDirtyAndPersistsAcrossRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "attrs.db")
	db, err := newMockDatabaseOperator(dbPath)
	if err != nil {
		t.Fatalf("newMockDatabaseOperator: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	migrateAttrsTable(t, db)

	am1 := &AttrsManager{db: db}
	item, err := am1.LoadById("QQ-Group:1001-QQ:2001")
	if err != nil {
		t.Fatalf("LoadById: %v", err)
	}
	item.Store("力量", ds.NewIntVal(60))
	item.Store("敏捷", ds.NewIntVal(50))
	if saveErr := am1.CheckForSave(); saveErr != nil {
		t.Fatalf("initial CheckForSave: %v", saveErr)
	}
	if !item.IsSaved {
		t.Fatal("expected IsSaved=true after initial CheckForSave")
	}

	// 删除不存在的属性不应把已保存卡片误标为脏。
	item.Delete("不存在的属性")
	if !item.IsSaved {
		t.Fatal("deleting a nonexistent attribute should keep IsSaved=true")
	}

	// 单独删除已存在属性必须同步标记为待保存并持久化。
	item.Delete("力量")
	if item.IsSaved {
		t.Fatal("expected IsSaved=false after deleting existing attribute")
	}
	if saveErr := am1.CheckForSave(); saveErr != nil {
		t.Fatalf("post-delete CheckForSave: %v", saveErr)
	}
	if !item.IsSaved {
		t.Fatal("expected IsSaved=true after persisting deletion")
	}

	// 模拟重启：新建空缓存 AttrsManager 从同一数据库重新读取。
	am2 := &AttrsManager{db: db}
	reloaded, err := am2.LoadById("QQ-Group:1001-QQ:2001")
	if err != nil {
		t.Fatalf("reload LoadById: %v", err)
	}
	if _, exists := reloaded.LoadX("力量"); exists {
		t.Fatal("deleted attribute 力量 reappeared after reload")
	}
	gotDex, exists := reloaded.LoadX("敏捷")
	if !exists || gotDex.ToString() != "50" {
		t.Fatalf("untouched attribute 敏捷 = (%v, %v), want (50, true)", gotDex, exists)
	}
}

func TestStDelAndDndBuffDeletePersistAcrossRestart(t *testing.T) {
	d, ep, _, _ := newExecuteNewTestDice(t)
	migrateAttrsTable(t, d.DBOperator)

	const groupID = "QQ-Group:30001"
	const userID = "QQ:40001"

	send := func(text string) {
		t.Helper()
		d.ImSession.ExecuteNew(ep, newGroupMsg(groupID, userID, text))
		waitForTestMessageTasks(t, d)
	}

	// 1. COC7 .st 设置属性后落盘，再单独执行 .st del 删除属性并模拟重启。
	send(".set coc")
	send(".st 力量60 敏捷50")
	if err := d.AttrsManager.CheckForSave(); err != nil {
		t.Fatalf("CheckForSave after .st: %v", err)
	}

	send(".st del 力量")
	if err := d.AttrsManager.CheckForSave(); err != nil {
		t.Fatalf("CheckForSave after .st del: %v", err)
	}

	reloadedCOC := &AttrsManager{db: d.DBOperator}
	cocCard, err := reloadedCOC.LoadById(groupID + "-" + userID)
	if err != nil {
		t.Fatalf("reload coc card: %v", err)
	}
	if _, exists := cocCard.LoadX("力量"); exists {
		t.Fatal("COC attribute 力量 deleted by .st del reappeared after restart")
	}
	if got, exists := cocCard.LoadX("敏捷"); !exists || got.ToString() != "50" {
		t.Fatalf("COC attribute 敏捷 = (%v, %v), want (50, true)", got, exists)
	}

	// 2. DND5E .buff 设置后落盘，再分别测试 .buff del 与 .buff clr 持久化（使用独立群组避免与 COC 卡规则冲突）。
	const dndGroupID = "QQ-Group:30002"
	sendDND := func(text string) {
		t.Helper()
		d.ImSession.ExecuteNew(ep, newGroupMsg(dndGroupID, userID, text))
		waitForTestMessageTasks(t, d)
	}

	sendDND(".set dnd")
	sendDND(".buff 力量:2 敏捷:1")
	if saveErr := d.AttrsManager.CheckForSave(); saveErr != nil {
		t.Fatalf("CheckForSave after .buff: %v", saveErr)
	}

	sendDND(".buff del 力量")
	if saveErr := d.AttrsManager.CheckForSave(); saveErr != nil {
		t.Fatalf("CheckForSave after .buff del: %v", saveErr)
	}

	reloadedDND1 := &AttrsManager{db: d.DBOperator}
	dndCard1, err := reloadedDND1.LoadById(dndGroupID + "-" + userID)
	if err != nil {
		t.Fatalf("reload dnd card after .buff del: %v", err)
	}
	if _, exists := dndCard1.LoadX("$buff_力量"); exists {
		t.Fatal("DND $buff_力量 deleted by .buff del reappeared after restart")
	}
	if _, exists := dndCard1.LoadX("$buff_敏捷"); !exists {
		t.Fatal("expected $buff_敏捷 to remain after .buff del 力量")
	}

	sendDND(".buff clr")
	if saveErr := d.AttrsManager.CheckForSave(); saveErr != nil {
		t.Fatalf("CheckForSave after .buff clr: %v", saveErr)
	}

	reloadedDND2 := &AttrsManager{db: d.DBOperator}
	dndCard2, err := reloadedDND2.LoadById(dndGroupID + "-" + userID)
	if err != nil {
		t.Fatalf("reload dnd card after .buff clr: %v", err)
	}
	if _, exists := dndCard2.LoadX("$buff_敏捷"); exists {
		t.Fatal("DND $buff_敏捷 cleared by .buff clr reappeared after restart")
	}
}
