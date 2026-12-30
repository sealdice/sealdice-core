package dice //nolint:testpackage

import (
	"path/filepath"
	"testing"

	ds "github.com/sealdice/dicescript"
	"gorm.io/gorm"

	"sealdice-core/dice/service"
	"sealdice-core/model"
	"sealdice-core/utils/constant"
)

type failingReadDBOperator struct {
	*mockDatabaseOperator
	readDB    *gorm.DB
	nilReadDB bool
}

func (f *failingReadDBOperator) GetDataDB(mode constant.DBMode) *gorm.DB {
	if mode == constant.READ {
		if f.nilReadDB {
			return nil
		}
		if f.readDB != nil {
			return f.readDB
		}
	}
	return f.mockDatabaseOperator.GetDataDB(mode)
}

func TestAttrsLoadByIdReturnsErrorWithoutOverwritingOnDBFailure(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "attrs.db")

	liveDB, err := newMockDatabaseOperator(dbPath)
	if err != nil {
		t.Fatalf("open live db: %v", err)
	}
	t.Cleanup(liveDB.Close)
	if migrateErr := liveDB.db.AutoMigrate(&model.AttributesItemModel{}); migrateErr != nil {
		t.Fatalf("automigrate attrs: %v", migrateErr)
	}

	// 写入一张带有属性、角色名与规则类型的既有角色卡。
	const cardID = "char-existing-01"
	dict := &ds.ValueMap{}
	dict.Store("力量", ds.NewIntVal(75))
	dict.Store("理智", ds.NewIntVal(60))
	rawData, err := ds.NewDictVal(dict).V().ToJSON()
	if err != nil {
		t.Fatalf("marshal attrs: %v", err)
	}
	if seedErr := service.AttrsPutById(liveDB, cardID, rawData, "克苏鲁调查员", "coc7"); seedErr != nil {
		t.Fatalf("seed attrs: %v", seedErr)
	}

	// 模拟读连接临时故障（已关闭的 SQLite 连接），写连接仍可用（复现故障后被 CheckForSave 写回空卡的最坏场景）。
	brokenRead, err := newMockDatabaseOperator(filepath.Join(dir, "broken-read.db"))
	if err != nil {
		t.Fatalf("open broken read db: %v", err)
	}
	brokenRead.Close()

	wrapper := &failingReadDBOperator{
		mockDatabaseOperator: liveDB,
		readDB:               brokenRead.db,
	}
	am := &AttrsManager{db: wrapper}

	// 1. 读库失败必须向上返回错误，不得创建空角色卡，也不得污染缓存。
	got, loadErr := am.LoadById(cardID)
	if loadErr == nil {
		t.Fatal("expected error when database read fails, got nil")
	}
	if got != nil {
		t.Fatalf("expected nil AttributesItem on db read error, got %+v", got)
	}
	if cached, exists := am.m.Load(cardID); exists || cached != nil {
		t.Fatalf("expected cache not polluted on db read error, got %+v", cached)
	}

	// 2. 即使此时触发自动保存，也不能将数据库中的原有角色卡覆盖为空数据。
	if saveErr := am.CheckForSave(); saveErr != nil {
		t.Fatalf("CheckForSave() unexpected error: %v", saveErr)
	}

	// 3. 恢复读库连接后，再次加载必须完整保留原有属性、角色名和规则类型。
	wrapper.readDB = nil
	recovered, err := am.LoadById(cardID)
	if err != nil {
		t.Fatalf("LoadById after recovery failed: %v", err)
	}
	if recovered.Name != "克苏鲁调查员" || recovered.SheetType != "coc7" {
		t.Fatalf("expected metadata preserved (克苏鲁调查员 / coc7), got (%q / %q)", recovered.Name, recovered.SheetType)
	}
	if v := recovered.Load("力量"); v == nil || v.ToString() != "75" {
		t.Fatalf("expected 力量=75 preserved, got %v", v)
	}
	if v := recovered.Load("理智"); v == nil || v.ToString() != "60" {
		t.Fatalf("expected 理智=60 preserved, got %v", v)
	}
	if !recovered.IsSaved {
		t.Fatal("expected recovered card marked IsSaved=true")
	}
}

func TestAttrsLoadByIdCreatesNewItemWhenRecordDoesNotExist(t *testing.T) {
	liveDB, err := newMockDatabaseOperator(filepath.Join(t.TempDir(), "attrs-new.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(liveDB.Close)
	if migrateErr := liveDB.db.AutoMigrate(&model.AttributesItemModel{}); migrateErr != nil {
		t.Fatalf("automigrate attrs: %v", migrateErr)
	}

	am := &AttrsManager{db: liveDB}
	item, err := am.LoadById("QQ-Group:1001-QQ:2002")
	if err != nil {
		t.Fatalf("expected missing record to initialize new item without error, got %v", err)
	}
	if item == nil {
		t.Fatal("expected non-nil new AttributesItem")
	}
	if item.ID != "QQ-Group:1001-QQ:2002" || item.IsSaved {
		t.Fatalf("unexpected new item state: %+v", item)
	}
}

func TestAttrsLoadByIdPreservesMetadataWhenExistingRowHasEmptyData(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   string
		data []byte
	}{
		{name: "nil_data", id: "char-empty-nil", data: nil},
		{name: "empty_slice_data", id: "char-empty-slice", data: []byte("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			liveDB, err := newMockDatabaseOperator(filepath.Join(t.TempDir(), "attrs-empty-data.db"))
			if err != nil {
				t.Fatalf("open db: %v", err)
			}
			t.Cleanup(liveDB.Close)
			if migrateErr := liveDB.db.AutoMigrate(&model.AttributesItemModel{}); migrateErr != nil {
				t.Fatalf("automigrate attrs: %v", migrateErr)
			}

			if createErr := liveDB.db.Create(&model.AttributesItemModel{
				Id:        tc.id,
				Data:      tc.data,
				Name:      "空白卡",
				SheetType: "dnd5e",
			}).Error; createErr != nil {
				t.Fatalf("seed empty-data row: %v", createErr)
			}

			am := &AttrsManager{db: liveDB}
			item, err := am.LoadById(tc.id)
			if err != nil {
				t.Fatalf("LoadById failed: %v", err)
			}
			if item.Name != "空白卡" || item.SheetType != "dnd5e" {
				t.Fatalf("expected metadata preserved for empty-data row, got (%q / %q)", item.Name, item.SheetType)
			}
			if saveErr := am.CheckForSave(); saveErr != nil {
				t.Fatalf("CheckForSave failed: %v", saveErr)
			}
			row, getErr := service.AttrsGetById(liveDB, tc.id)
			if getErr != nil {
				t.Fatalf("AttrsGetById failed: %v", getErr)
			}
			if row.Name != "空白卡" || row.SheetType != "dnd5e" {
				t.Fatalf("expected persisted metadata preserved after CheckForSave, got (%q / %q)", row.Name, row.SheetType)
			}
		})
	}
}

func TestAttrsLoadByIdRejectsCorruptAndNonDictJSONWithoutPollutingCache(t *testing.T) {
	liveDB, err := newMockDatabaseOperator(filepath.Join(t.TempDir(), "attrs-corrupt.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(liveDB.Close)
	if migrateErr := liveDB.db.AutoMigrate(&model.AttributesItemModel{}); migrateErr != nil {
		t.Fatalf("automigrate attrs: %v", migrateErr)
	}

	cases := []struct {
		name string
		id   string
		data []byte
	}{
		{name: "corrupt_json", id: "char-corrupt", data: []byte("{invalid")},
		{name: "non_dict_json", id: "char-non-dict", data: []byte("{}")},
	}

	am := &AttrsManager{db: liveDB}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if createErr := liveDB.db.Create(&model.AttributesItemModel{
				Id:        tc.id,
				Data:      tc.data,
				Name:      "受损卡",
				SheetType: "coc7",
			}).Error; createErr != nil {
				t.Fatalf("seed row: %v", createErr)
			}
			item, loadErr := am.LoadById(tc.id)
			if loadErr == nil || item != nil {
				t.Fatalf("expected error and nil item for %s, got item=%v err=%v", tc.name, item, loadErr)
			}
			if cached, exists := am.m.Load(tc.id); exists || cached != nil {
				t.Fatalf("expected cache not polluted for %s, got %+v", tc.name, cached)
			}
			if saveErr := am.CheckForSave(); saveErr != nil {
				t.Fatalf("CheckForSave failed: %v", saveErr)
			}
			row, getErr := service.AttrsGetById(liveDB, tc.id)
			if getErr != nil {
				t.Fatalf("AttrsGetById failed: %v", getErr)
			}
			if string(row.Data) != string(tc.data) {
				t.Fatalf("expected original DB row untouched, got %q want %q", string(row.Data), string(tc.data))
			}
		})
	}
}

func TestAttrsLoadReturnsErrorWhenDBUninitialized(t *testing.T) {
	amNil := &AttrsManager{}
	if item, err := amNil.LoadById("uninitialized-card"); err == nil || item != nil {
		t.Fatalf("expected LoadById error with nil db, got item=%v err=%v", item, err)
	}
	if item, err := amNil.Load("QQ-Group:1", "QQ:2"); err == nil || item != nil {
		t.Fatalf("expected Load error with nil db, got item=%v err=%v", item, err)
	}

	liveDB, err := newMockDatabaseOperator(filepath.Join(t.TempDir(), "attrs-nil-read.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(liveDB.Close)
	amNilRead := &AttrsManager{
		db: &failingReadDBOperator{
			mockDatabaseOperator: liveDB,
			nilReadDB:            true,
		},
	}
	if item, err := amNilRead.LoadById("nil-read-card"); err == nil || item != nil {
		t.Fatalf("expected LoadById error with nil read DB, got item=%v err=%v", item, err)
	}
	if item, err := amNilRead.Load("QQ-Group:1", "QQ:2"); err == nil || item != nil {
		t.Fatalf("expected Load error with nil read DB, got item=%v err=%v", item, err)
	}
}

func TestAttrsCallersPropagateReadErrorsWithoutMaskingAsEmpty(t *testing.T) {
	ctx := &MsgContext{
		Dice: &Dice{
			AttrsManager: &AttrsManager{},
		},
		Group:  &GroupInfo{GroupID: "QQ-Group:9999"},
		Player: &GroupPlayerInfo{UserID: "QQ:8888"},
	}

	if _, err := (RIList{}).loadByCurGroup(ctx); err == nil {
		t.Fatal("expected RIList.loadByCurGroup to propagate DB read error instead of returning empty list")
	}
	if err := (RIList{{name: "goblin", val: 15}}).saveToGroup(ctx); err == nil {
		t.Fatal("expected RIList.saveToGroup to propagate DB read error")
	}
	if _, _, err := cmdStSortNamesByTmpl(ctx, &GameSystemTemplate{}, nil, 0, false); err == nil {
		t.Fatal("expected cmdStSortNamesByTmpl to propagate DB read error instead of returning empty list")
	}
}
