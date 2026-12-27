package dice //nolint:testpackage

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ds "github.com/sealdice/dicescript"

	"sealdice-core/dice/service"
	"sealdice-core/model"
	"sealdice-core/utils/dboperator/engine"
)

func newAttrsTestDB(t *testing.T) *mockDatabaseOperator {
	t.Helper()
	db, err := newMockDatabaseOperator(filepath.Join(t.TempDir(), "attrs.db"))
	if err != nil {
		t.Fatalf("open mock db: %v", err)
	}
	t.Cleanup(db.Close)
	// CGO SQLite 默认 journal_mode=DELETE 且 busy_timeout=0；开启 WAL 与 busy_timeout 避免并发压力测试偶发 SQLITE_BUSY。
	if execErr := db.db.Exec("PRAGMA busy_timeout = 5000; PRAGMA journal_mode = WAL;").Error; execErr != nil {
		t.Fatalf("configure sqlite pragmas: %v", execErr)
	}
	if migrateErr := db.db.AutoMigrate(&model.AttributesItemModel{}); migrateErr != nil {
		t.Fatalf("automigrate attrs: %v", migrateErr)
	}
	return db
}

func loadPersistedAttrsDict(t *testing.T, db engine.DatabaseOperator, id string) (*model.AttributesItemModel, *ds.ValueMap) {
	t.Helper()
	row, err := service.AttrsGetById(db, id)
	if err != nil {
		t.Fatalf("AttrsGetById(%s) error: %v", id, err)
	}
	if row == nil || !row.IsDataExists() {
		return row, nil
	}
	v, err := ds.VMValueFromJSON(row.Data)
	if err != nil {
		t.Fatalf("VMValueFromJSON(%s) error: %v", id, err)
	}
	dd, ok := v.ReadDictData()
	if !ok || dd.Dict == nil {
		t.Fatalf("unexpected non-dict value for %s", id)
	}
	return row, dd.Dict
}

func TestAttrsCheckForSavePreservesDirtyWhenModifiedDuringBatchWrite(t *testing.T) {
	db := newAttrsTestDB(t)
	am := &AttrsManager{db: db}

	item, err := am.LoadById("card-concurrent-save")
	if err != nil {
		t.Fatalf("LoadById failed: %v", err)
	}
	item.Store("力量", ds.NewIntVal(50))
	item.Store("中毒", ds.NewIntVal(1))

	enteredBatch := make(chan struct{})
	releaseBatch := make(chan struct{})
	var batchCalls atomic.Int32
	am.batchUpsertFn = func(operator engine.DatabaseOperator, saveList []*service.AttributesBatchUpsertModel) error {
		if batchCalls.Add(1) == 1 {
			close(enteredBatch)
			<-releaseBatch
		}
		return service.AttrsPutsByIDBatch(operator, saveList)
	}

	saveErrCh := make(chan error, 1)
	go func() {
		saveErrCh <- am.CheckForSave()
	}()

	// 等待第一次自动保存进入写库阶段后，并发追加属性、删除属性与修改规则类型。
	<-enteredBatch
	item.Store("敏捷", ds.NewIntVal(80))
	item.Delete("中毒")
	item.SetSheetType("coc7")
	close(releaseBatch)

	if firstErr := <-saveErrCh; firstErr != nil {
		t.Fatalf("first CheckForSave failed: %v", firstErr)
	}

	// 旧快照落盘完成后，不能清除新修改对应的待保存标记。
	if item.IsSavedSnapshot() {
		t.Fatal("expected IsSaved to remain false after concurrent write during CheckForSave")
	}

	// 再次执行保存应将并发修改完整写入数据库，并清除待保存标记。
	if secondErr := am.CheckForSave(); secondErr != nil {
		t.Fatalf("second CheckForSave failed: %v", secondErr)
	}
	if !item.IsSavedSnapshot() {
		t.Fatal("expected IsSaved=true after second CheckForSave")
	}

	row, dict := loadPersistedAttrsDict(t, db, "card-concurrent-save")
	if row.SheetType != "coc7" {
		t.Fatalf("expected persisted sheetType=coc7, got %q", row.SheetType)
	}
	if v, ok := dict.Load("力量"); !ok || v.ToString() != "50" {
		t.Fatalf("expected 力量=50 persisted, got %v (ok=%v)", v, ok)
	}
	if v, ok := dict.Load("敏捷"); !ok || v.ToString() != "80" {
		t.Fatalf("expected 敏捷=80 persisted, got %v (ok=%v)", v, ok)
	}
	if _, ok := dict.Load("中毒"); ok {
		t.Fatal("expected deleted attr 中毒 absent from persisted snapshot")
	}
}

func TestAttrsCheckForSavePreservesDirtyWhenOnlyDeletedDuringBatchWrite(t *testing.T) {
	db := newAttrsTestDB(t)
	am := &AttrsManager{db: db}

	item, err := am.LoadById("card-concurrent-delete-only")
	if err != nil {
		t.Fatalf("LoadById failed: %v", err)
	}
	item.Store("hp", ds.NewIntVal(10))
	item.Store("poison", ds.NewIntVal(1))

	enteredBatch := make(chan struct{})
	releaseBatch := make(chan struct{})
	var batchCalls atomic.Int32
	am.batchUpsertFn = func(operator engine.DatabaseOperator, saveList []*service.AttributesBatchUpsertModel) error {
		if batchCalls.Add(1) == 1 {
			close(enteredBatch)
			<-releaseBatch
		}
		return service.AttrsPutsByIDBatch(operator, saveList)
	}

	saveErrCh := make(chan error, 1)
	go func() {
		saveErrCh <- am.CheckForSave()
	}()

	<-enteredBatch
	// 在旧快照写库期间仅调用 Delete，revision 递增应阻止旧快照将 IsSaved 误置为 true。
	item.Delete("poison")
	close(releaseBatch)

	if firstErr := <-saveErrCh; firstErr != nil {
		t.Fatalf("first CheckForSave failed: %v", firstErr)
	}
	if item.IsSavedSnapshot() {
		t.Fatal("expected IsSaved to remain false after concurrent Delete during CheckForSave")
	}
	if secondErr := am.CheckForSave(); secondErr != nil {
		t.Fatalf("second CheckForSave failed: %v", secondErr)
	}
	_, dict := loadPersistedAttrsDict(t, db, "card-concurrent-delete-only")
	if _, ok := dict.Load("poison"); ok {
		t.Fatal("expected poison deleted after second CheckForSave")
	}
}

func TestAttrsCheckForSaveErrorKeepsDirty(t *testing.T) {
	db := newAttrsTestDB(t)
	am := &AttrsManager{db: db}

	item, err := am.LoadById("card-save-error")
	if err != nil {
		t.Fatalf("LoadById failed: %v", err)
	}
	item.Store("hp", ds.NewIntVal(18))

	am.batchUpsertFn = func(_ engine.DatabaseOperator, _ []*service.AttributesBatchUpsertModel) error {
		return errors.New("simulated batch write error")
	}
	if saveErr := am.CheckForSave(); saveErr == nil {
		t.Fatal("expected CheckForSave to propagate batch write error")
	}
	if item.IsSavedSnapshot() {
		t.Fatal("expected IsSaved to remain false when CheckForSave fails")
	}
}

func TestAttrsCheckForSaveDoesNotPanicOrClobberReplacedCacheEntry(t *testing.T) {
	db := newAttrsTestDB(t)
	am := &AttrsManager{db: db}

	oldItem, err := am.LoadById("card-replaced")
	if err != nil {
		t.Fatalf("LoadById failed: %v", err)
	}
	oldItem.Store("hp", ds.NewIntVal(10))

	deletedItem, err := am.LoadById("card-removed-from-cache")
	if err != nil {
		t.Fatalf("LoadById failed: %v", err)
	}
	deletedItem.Store("hp", ds.NewIntVal(12))

	enteredBatch := make(chan struct{})
	releaseBatch := make(chan struct{})
	am.batchUpsertFn = func(operator engine.DatabaseOperator, saveList []*service.AttributesBatchUpsertModel) error {
		close(enteredBatch)
		<-releaseBatch
		return service.AttrsPutsByIDBatch(operator, saveList)
	}

	saveErrCh := make(chan error, 1)
	go func() {
		saveErrCh <- am.CheckForSave()
	}()

	<-enteredBatch
	// 模拟批量写库期间外部直接从缓存删除一项，并把另一项替换为全新未保存对象。
	am.m.Delete("card-removed-from-cache")
	replacement := &AttributesItem{
		ID:       "card-replaced",
		valueMap: &ds.ValueMap{},
		IsSaved:  false,
		revision: 1,
	}
	replacement.Store("hp", ds.NewIntVal(99))
	am.m.Store("card-replaced", replacement)
	close(releaseBatch)

	if saveErr := <-saveErrCh; saveErr != nil {
		t.Fatalf("CheckForSave failed: %v", saveErr)
	}
	if replacement.IsSavedSnapshot() {
		t.Fatal("expected replacement cache item NOT marked saved by older item's batch save")
	}
}

func TestAttrsLoadByIdDeduplicatesConcurrentCacheMiss(t *testing.T) {
	db := newAttrsTestDB(t)
	const cardID = "card-concurrent-miss"

	seedDict := &ds.ValueMap{}
	seedDict.Store("理智", ds.NewIntVal(65))
	rawData, err := ds.NewDictVal(seedDict).V().ToJSON()
	if err != nil {
		t.Fatalf("marshal seed: %v", err)
	}
	if seedErr := service.AttrsPutById(db, cardID, rawData, "调查员A", "coc7"); seedErr != nil {
		t.Fatalf("seed db: %v", seedErr)
	}

	am := &AttrsManager{db: db}
	enteredDB := make(chan struct{})
	releaseDB := make(chan struct{})
	var dbReadCount atomic.Int32
	am.getByIDFn = func(operator engine.DatabaseOperator, id string) (*model.AttributesItemModel, error) {
		if dbReadCount.Add(1) == 1 {
			close(enteredDB)
			<-releaseDB
		}
		return service.AttrsGetById(operator, id)
	}

	const workers = 8
	results := make([]*AttributesItem, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for idx := range workers {
		go func(i int) {
			defer wg.Done()
			item, loadErr := am.LoadById(cardID)
			results[i] = item
			errs[i] = loadErr
			if loadErr == nil && item != nil {
				item.Store(fmt.Sprintf("k%d", i), ds.NewIntVal(ds.IntType(i)))
			}
		}(idx)
	}

	<-enteredDB
	// 放行首次读库，此时其他并发请求应排队等待并复用首次缓存对象。
	close(releaseDB)
	wg.Wait()

	if gotReads := dbReadCount.Load(); gotReads != 1 {
		t.Fatalf("expected exactly 1 DB read for concurrent cache miss, got %d", gotReads)
	}
	first := results[0]
	if first == nil {
		t.Fatal("expected non-nil AttributesItem")
	}
	for idx := range workers {
		if errs[idx] != nil {
			t.Fatalf("worker %d failed: %v", idx, errs[idx])
		}
		if results[idx] != first {
			t.Fatalf("worker %d got distinct *AttributesItem pointer: %p != %p", idx, results[idx], first)
		}
	}

	// 所有并发写入必须留在同一缓存对象上且成功持久化。
	if saveErr := am.CheckForSave(); saveErr != nil {
		t.Fatalf("CheckForSave failed: %v", saveErr)
	}
	_, dict := loadPersistedAttrsDict(t, db, cardID)
	for idx := range workers {
		key := fmt.Sprintf("k%d", idx)
		if v, ok := dict.Load(key); !ok || v.ToString() != strconv.Itoa(idx) {
			t.Fatalf("expected %s=%d persisted, got %v (ok=%v)", key, idx, v, ok)
		}
	}
}

func TestAttrsCharDeleteCoordinatesWithSaveAndLoadById(t *testing.T) {
	db := newAttrsTestDB(t)
	am := &AttrsManager{db: db}
	const cardID = "card-delete-race"

	item, err := am.LoadById(cardID)
	if err != nil {
		t.Fatalf("LoadById failed: %v", err)
	}
	item.Store("hp", ds.NewIntVal(15))

	enteredBatch := make(chan struct{})
	releaseBatch := make(chan struct{})
	am.batchUpsertFn = func(operator engine.DatabaseOperator, saveList []*service.AttributesBatchUpsertModel) error {
		close(enteredBatch)
		<-releaseBatch
		return service.AttrsPutsByIDBatch(operator, saveList)
	}

	saveErrCh := make(chan error, 1)
	go func() {
		saveErrCh <- am.CheckForSave()
	}()
	<-enteredBatch

	// 在批量保存进行中触发 CharDelete，必须阻塞在 persistMu 上直到保存结束，随后删除且不得复活。
	delErrCh := make(chan error, 1)
	go func() {
		delErrCh <- am.CharDelete(cardID)
	}()
	select {
	case unexpectedErr := <-delErrCh:
		t.Fatalf("expected CharDelete to wait for in-flight CheckForSave, returned early with: %v", unexpectedErr)
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseBatch)
	if saveErr := <-saveErrCh; saveErr != nil {
		t.Fatalf("CheckForSave failed: %v", saveErr)
	}
	if delErr := <-delErrCh; delErr != nil {
		t.Fatalf("CharDelete failed: %v", delErr)
	}

	if cached, ok := am.m.Load(cardID); ok || cached != nil {
		t.Fatalf("expected deleted card absent from cache, got %+v", cached)
	}
	row, dict := loadPersistedAttrsDict(t, db, cardID)
	if dict != nil || (row != nil && row.Id != "") {
		t.Fatalf("expected deleted card absent from DB, got row=%+v", row)
	}

	// 验证 LoadById 慢路径与 CharDelete 并发时，CharDelete 必须等待同键分片锁并清理缓存，不得复活旧记录。
	reseedDict := &ds.ValueMap{}
	reseedDict.Store("hp", ds.NewIntVal(20))
	reseedRaw, err := ds.NewDictVal(reseedDict).V().ToJSON()
	if err != nil {
		t.Fatalf("marshal re-seed dict: %v", err)
	}
	if seedErr := service.AttrsPutById(db, cardID, reseedRaw, "旧卡", "coc7"); seedErr != nil {
		t.Fatalf("re-seed db: %v", seedErr)
	}
	enteredLoad := make(chan struct{})
	releaseLoad := make(chan struct{})
	am.batchUpsertFn = nil
	am.getByIDFn = func(operator engine.DatabaseOperator, id string) (*model.AttributesItemModel, error) {
		close(enteredLoad)
		<-releaseLoad
		return service.AttrsGetById(operator, id)
	}

	type loadRes struct {
		item *AttributesItem
		err  error
	}
	loadDone := make(chan loadRes, 1)
	go func() {
		loaded, loadErr := am.LoadById(cardID)
		loadDone <- loadRes{item: loaded, err: loadErr}
	}()
	<-enteredLoad

	del2Done := make(chan error, 1)
	go func() {
		del2Done <- am.CharDelete(cardID)
	}()
	select {
	case unexpectedErr := <-del2Done:
		t.Fatalf("expected CharDelete to wait for in-flight LoadById keyLock, returned early with: %v", unexpectedErr)
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseLoad)
	gotLoad := <-loadDone
	if delErr := <-del2Done; delErr != nil {
		t.Fatalf("second CharDelete failed: %v", delErr)
	}
	if gotLoad.err != nil {
		t.Fatalf("concurrent LoadById failed: %v", gotLoad.err)
	}
	if gotLoad.item == nil || !gotLoad.item.isEvicted() {
		t.Fatal("expected loaded item marked evicted after CharDelete")
	}
	if cached, ok := am.m.Load(cardID); ok || cached != nil {
		t.Fatalf("expected cache clean after LoadById+CharDelete race, got %+v", cached)
	}
}

func TestAttrsCheckAndFreeUnusedRevalidatesVersionAndUsageBeforeEvict(t *testing.T) {
	t.Run("concurrent_write_skips_evict_and_preserves_dirty", func(t *testing.T) {
		db := newAttrsTestDB(t)
		am := &AttrsManager{db: db, idleTimeout: 10 * time.Minute}
		const cardID = "card-idle-write"

		item, err := am.LoadById(cardID)
		if err != nil {
			t.Fatalf("LoadById failed: %v", err)
		}
		item.Store("hp", ds.NewIntVal(10))
		oldTS := time.Now().Add(-20 * time.Minute).Unix()
		item.mu.Lock()
		item.LastUsedTime = oldTS
		item.LastModifiedTime = oldTS
		item.mu.Unlock()

		enteredBatch := make(chan struct{})
		releaseBatch := make(chan struct{})
		am.batchUpsertFn = func(operator engine.DatabaseOperator, saveList []*service.AttributesBatchUpsertModel) error {
			close(enteredBatch)
			<-releaseBatch
			return service.AttrsPutsByIDBatch(operator, saveList)
		}

		freeErrCh := make(chan error, 1)
		go func() {
			freeErrCh <- am.CheckAndFreeUnused()
		}()

		<-enteredBatch
		// 回收落盘期间发生新写入。
		item.Store("hp", ds.NewIntVal(25))
		close(releaseBatch)

		if freeErr := <-freeErrCh; freeErr != nil {
			t.Fatalf("CheckAndFreeUnused failed: %v", freeErr)
		}
		if cur, ok := am.m.Load(cardID); !ok || cur != item {
			t.Fatal("expected actively modified item NOT evicted from cache")
		}
		if item.IsSavedSnapshot() {
			t.Fatal("expected item to remain dirty after concurrent Store during CheckAndFreeUnused")
		}

		am.batchUpsertFn = nil
		if saveErr := am.CheckForSave(); saveErr != nil {
			t.Fatalf("CheckForSave failed: %v", saveErr)
		}
		_, dict := loadPersistedAttrsDict(t, db, cardID)
		if v, ok := dict.Load("hp"); !ok || v.ToString() != "25" {
			t.Fatalf("expected hp=25 persisted, got %v (ok=%v)", v, ok)
		}
	})

	t.Run("concurrent_read_marks_saved_but_skips_evict", func(t *testing.T) {
		db := newAttrsTestDB(t)
		am := &AttrsManager{db: db, idleTimeout: 10 * time.Minute}
		const cardID = "card-idle-read"

		item, err := am.LoadById(cardID)
		if err != nil {
			t.Fatalf("LoadById failed: %v", err)
		}
		item.Store("mp", ds.NewIntVal(12))
		oldTS := time.Now().Add(-20 * time.Minute).Unix()
		item.mu.Lock()
		item.LastUsedTime = oldTS
		item.LastModifiedTime = oldTS
		item.mu.Unlock()

		enteredBatch := make(chan struct{})
		releaseBatch := make(chan struct{})
		am.batchUpsertFn = func(operator engine.DatabaseOperator, saveList []*service.AttributesBatchUpsertModel) error {
			close(enteredBatch)
			<-releaseBatch
			return service.AttrsPutsByIDBatch(operator, saveList)
		}

		freeErrCh := make(chan error, 1)
		go func() {
			freeErrCh <- am.CheckAndFreeUnused()
		}()

		<-enteredBatch
		// 回收落盘期间有请求通过 LoadById 读取该卡。
		got, loadErr := am.LoadById(cardID)
		if loadErr != nil || got != item {
			t.Fatalf("concurrent LoadById failed: got=%p err=%v", got, loadErr)
		}
		close(releaseBatch)

		if freeErr := <-freeErrCh; freeErr != nil {
			t.Fatalf("CheckAndFreeUnused failed: %v", freeErr)
		}
		if !item.IsSavedSnapshot() {
			t.Fatal("expected unmodified item marked saved after batch write")
		}
		if cur, ok := am.m.Load(cardID); !ok || cur != item {
			t.Fatal("expected recently read item NOT evicted from cache")
		}
	})

	t.Run("truly_idle_item_is_saved_and_evicted", func(t *testing.T) {
		db := newAttrsTestDB(t)
		am := &AttrsManager{db: db, idleTimeout: 10 * time.Minute}
		const cardID = "card-truly-idle"

		item, err := am.LoadById(cardID)
		if err != nil {
			t.Fatalf("LoadById failed: %v", err)
		}
		item.Store("san", ds.NewIntVal(55))
		oldTS := time.Now().Add(-20 * time.Minute).Unix()
		item.mu.Lock()
		item.LastUsedTime = oldTS
		item.LastModifiedTime = oldTS
		item.mu.Unlock()

		if freeErr := am.CheckAndFreeUnused(); freeErr != nil {
			t.Fatalf("CheckAndFreeUnused failed: %v", freeErr)
		}
		if !item.IsSavedSnapshot() || !item.isEvicted() {
			t.Fatalf("expected idle item saved and evicted, saved=%v evicted=%v", item.IsSavedSnapshot(), item.isEvicted())
		}
		if cur, ok := am.m.Load(cardID); ok || cur != nil {
			t.Fatalf("expected evicted item removed from cache, got %+v", cur)
		}

		reloaded, reloadErr := am.LoadById(cardID)
		if reloadErr != nil {
			t.Fatalf("reload after evict failed: %v", reloadErr)
		}
		if reloaded == item {
			t.Fatal("expected fresh *AttributesItem after eviction")
		}
		if v := reloaded.Load("san"); v == nil || v.ToString() != "55" {
			t.Fatalf("expected san=55 reloaded from DB, got %v", v)
		}
	})

	t.Run("clean_idle_item_evicts_without_db_write", func(t *testing.T) {
		db := newAttrsTestDB(t)
		am := &AttrsManager{db: db, idleTimeout: 10 * time.Minute}
		const cardID = "card-clean-idle"

		item, err := am.LoadById(cardID)
		if err != nil {
			t.Fatalf("LoadById failed: %v", err)
		}
		item.Store("dex", ds.NewIntVal(70))
		if saveErr := am.CheckForSave(); saveErr != nil {
			t.Fatalf("CheckForSave failed: %v", saveErr)
		}
		oldTS := time.Now().Add(-20 * time.Minute).Unix()
		item.mu.Lock()
		item.LastUsedTime = oldTS
		item.LastModifiedTime = oldTS
		item.mu.Unlock()

		var batchCalls atomic.Int32
		am.batchUpsertFn = func(operator engine.DatabaseOperator, saveList []*service.AttributesBatchUpsertModel) error {
			batchCalls.Add(1)
			return service.AttrsPutsByIDBatch(operator, saveList)
		}
		if freeErr := am.CheckAndFreeUnused(); freeErr != nil {
			t.Fatalf("CheckAndFreeUnused failed: %v", freeErr)
		}
		if got := batchCalls.Load(); got != 0 {
			t.Fatalf("expected 0 DB writes for already-saved idle item, got %d", got)
		}
		if cur, ok := am.m.Load(cardID); ok || cur != nil {
			t.Fatalf("expected clean idle item evicted, got %+v", cur)
		}
	})

	t.Run("batch_write_error_does_not_evict_or_mark_saved", func(t *testing.T) {
		db := newAttrsTestDB(t)
		am := &AttrsManager{db: db, idleTimeout: 10 * time.Minute}
		const cardID = "card-evict-db-error"

		item, err := am.LoadById(cardID)
		if err != nil {
			t.Fatalf("LoadById failed: %v", err)
		}
		item.Store("con", ds.NewIntVal(60))
		oldTS := time.Now().Add(-20 * time.Minute).Unix()
		item.mu.Lock()
		item.LastUsedTime = oldTS
		item.LastModifiedTime = oldTS
		item.mu.Unlock()

		am.batchUpsertFn = func(_ engine.DatabaseOperator, _ []*service.AttributesBatchUpsertModel) error {
			return errors.New("simulated evict batch error")
		}
		if freeErr := am.CheckAndFreeUnused(); freeErr == nil {
			t.Fatal("expected CheckAndFreeUnused to return batch write error")
		}
		if item.IsSavedSnapshot() || item.isEvicted() {
			t.Fatalf("expected item dirty and not evicted on error, saved=%v evicted=%v", item.IsSavedSnapshot(), item.isEvicted())
		}
		if cur, ok := am.m.Load(cardID); !ok || cur != item {
			t.Fatal("expected item kept in cache when batch save fails")
		}
	})
}

func TestAttrsSaveItemAndSaveToDBPreserveDirtyOnConcurrentWrite(t *testing.T) {
	t.Run("SaveItem", func(t *testing.T) {
		db := newAttrsTestDB(t)
		am := &AttrsManager{db: db}
		const cardID = "card-save-item"

		item, err := am.LoadById(cardID)
		if err != nil {
			t.Fatalf("LoadById failed: %v", err)
		}
		item.SetName("原名")

		enteredPut := make(chan struct{})
		releasePut := make(chan struct{})
		am.putByIDFn = func(operator engine.DatabaseOperator, id string, data []byte, name, sheetType string) error {
			close(enteredPut)
			<-releasePut
			return service.AttrsPutById(operator, id, data, name, sheetType)
		}

		errCh := make(chan error, 1)
		go func() {
			errCh <- am.SaveItem(item)
		}()

		<-enteredPut
		// 直接保存进行中并发再次改名。
		item.SetName("新名")
		close(releasePut)

		if saveErr := <-errCh; saveErr != nil {
			t.Fatalf("SaveItem failed: %v", saveErr)
		}
		if item.IsSavedSnapshot() {
			t.Fatal("expected item to stay dirty after concurrent SetName during SaveItem")
		}

		am.putByIDFn = nil
		if saveErr := am.CheckForSave(); saveErr != nil {
			t.Fatalf("CheckForSave failed: %v", saveErr)
		}
		row, _ := loadPersistedAttrsDict(t, db, cardID)
		if row.Name != "新名" {
			t.Fatalf("expected persisted name=新名, got %q", row.Name)
		}
	})

	t.Run("SaveToDB", func(t *testing.T) {
		db := newAttrsTestDB(t)
		am := &AttrsManager{db: db}
		const cardID = "card-save-to-db"

		item, err := am.LoadById(cardID)
		if err != nil {
			t.Fatalf("LoadById failed: %v", err)
		}
		item.SetName("直写名")
		item.Store("luck", ds.NewIntVal(50))

		enteredPut := make(chan struct{})
		releasePut := make(chan struct{})
		var putCalls atomic.Int32
		am.putByIDFn = func(operator engine.DatabaseOperator, id string, data []byte, name, sheetType string) error {
			if putCalls.Add(1) == 1 {
				close(enteredPut)
				<-releasePut
			}
			return service.AttrsPutById(operator, id, data, name, sheetType)
		}

		doneCh := make(chan struct{})
		go func() {
			item.SaveToDB(db)
			close(doneCh)
		}()

		<-enteredPut
		// 直接调用 SaveToDB 写库期间发生并发修改，旧快照落盘后不得清除脏标记。
		item.Store("luck", ds.NewIntVal(88))
		close(releasePut)
		<-doneCh

		if item.IsSavedSnapshot() {
			t.Fatal("expected SaveToDB to keep item dirty after concurrent Store during write")
		}

		am.putByIDFn = nil
		if saveErr := am.CheckForSave(); saveErr != nil {
			t.Fatalf("CheckForSave failed: %v", saveErr)
		}
		row, dict := loadPersistedAttrsDict(t, db, cardID)
		if row.Name != "直写名" {
			t.Fatalf("expected persisted name=直写名, got %q", row.Name)
		}
		if v, ok := dict.Load("luck"); !ok || v.ToString() != "88" {
			t.Fatalf("expected luck=88 persisted, got %v (ok=%v)", v, ok)
		}

		// 删除后已驱逐对象再次直接调用 SaveToDB，不得在数据库中复活该记录。
		if delErr := am.CharDelete(cardID); delErr != nil {
			t.Fatalf("CharDelete failed: %v", delErr)
		}
		item.SaveToDB(db)
		deletedRow, deletedDict := loadPersistedAttrsDict(t, db, cardID)
		if deletedDict != nil || (deletedRow != nil && deletedRow.Id != "") {
			t.Fatalf("expected evicted SaveToDB not to resurrect deleted row, got %+v", deletedRow)
		}
	})
}

func TestAttrsMigrateCachedEntriesPreservesExistingTarget(t *testing.T) {
	db := newAttrsTestDB(t)
	am := &AttrsManager{db: db}

	oldItem, err := am.LoadById("old-group-user")
	if err != nil {
		t.Fatalf("LoadById old failed: %v", err)
	}
	oldItem.Store("hp", ds.NewIntVal(10))

	// 场景 1：目标新键不存在，迁移应安全重命名并递增 revision。
	am.MigrateCachedEntries(map[string]string{"old-group-user": "旧卡新名"}, func(id string) string {
		if id == "old-group-user" {
			return "new-group-user"
		}
		return id
	})
	if cur, ok := am.m.Load("old-group-user"); ok || cur != nil {
		t.Fatalf("expected old key removed after migration, got %+v", cur)
	}
	moved, ok := am.m.Load("new-group-user")
	if !ok || moved != oldItem {
		t.Fatalf("expected item moved to new key, got ok=%v ptr=%p", ok, moved)
	}
	if moved.GetID() != "new-group-user" || moved.GetName() != "旧卡新名" {
		t.Fatalf("unexpected migrated metadata: id=%q name=%q", moved.GetID(), moved.GetName())
	}

	// 场景 2：目标新键已有活跃缓存条目，迁移不得覆盖活跃条目。
	legacyItem, err := am.LoadById("legacy-2")
	if err != nil {
		t.Fatalf("LoadById legacy-2 failed: %v", err)
	}
	liveTarget, err := am.LoadById("target-2")
	if err != nil {
		t.Fatalf("LoadById target-2 failed: %v", err)
	}
	liveTarget.Store("str", ds.NewIntVal(95))

	am.MigrateCachedEntries(nil, func(id string) string {
		if id == "legacy-2" {
			return "target-2"
		}
		return id
	})
	if cur, exists := am.m.Load("target-2"); !exists || cur != liveTarget {
		t.Fatalf("expected existing live target entry preserved, got exists=%v ptr=%p want=%p", exists, cur, liveTarget)
	}
	if !legacyItem.isEvicted() {
		t.Fatal("expected superseded legacy item marked evicted")
	}
}

func TestAttrsItemNilValueMapAndConcurrentSafety(t *testing.T) {
	item := &AttributesItem{ID: "nil-vm-card", IsSaved: true}

	if v := item.Load("hp"); v != nil {
		t.Fatalf("expected nil on empty valueMap Load, got %v", v)
	}
	if _, ok := item.LoadX("hp"); ok {
		t.Fatal("expected ok=false on empty valueMap LoadX")
	}
	if item.Len() != 0 || len(item.ToArrayKeys()) != 0 || len(item.ToArrayValues()) != 0 || len(item.ToArrayItems()) != 0 {
		t.Fatal("expected empty collections for nil valueMap")
	}
	item.Range(func(_ string, _ *ds.VMValue) bool {
		t.Fatal("Range callback should not run for nil valueMap")
		return true
	})
	item.Delete("hp")

	// 并发触发 ensureValueMapLocked() 初始化与读取，不得出现数据竞争或 panic。
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 20 {
			item.Store(fmt.Sprintf("k%d", i), ds.NewIntVal(ds.IntType(i)))
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 20 {
			_ = item.Load(fmt.Sprintf("k%d", i))
			_, _ = item.LoadX(fmt.Sprintf("k%d", i))
			_ = item.Len()
			_ = item.ToArrayKeys()
			item.Range(func(_ string, _ *ds.VMValue) bool { return true })
		}
	}()
	wg.Wait()
}

func TestAttrsManagerConcurrentStress(t *testing.T) {
	db := newAttrsTestDB(t)
	am := &AttrsManager{db: db, idleTimeout: time.Nanosecond}

	const numCards = 6
	const workers = 6
	var wg sync.WaitGroup

	// 并发读写删
	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for step := range 25 {
				id := fmt.Sprintf("stress-card-%d", (workerID+step)%numCards)
				item, err := am.LoadById(id)
				if err != nil || item == nil {
					t.Errorf("LoadById(%s) error: %v", id, err)
					return
				}
				item.Store(fmt.Sprintf("attr_%d", workerID), ds.NewIntVal(ds.IntType(step)))
				_ = item.Load(fmt.Sprintf("attr_%d", workerID))
				_, _ = item.LoadX("missing")
				if step%7 == 0 {
					item.SetSheetType("coc7")
					item.SetName(fmt.Sprintf("name_%d", step))
				}
				if step%11 == 0 {
					if saveErr := am.SaveItem(item); saveErr != nil {
						t.Errorf("SaveItem(%s) error: %v", id, saveErr)
					}
				}
				if step%13 == 0 {
					if delErr := am.CharDelete(id); delErr != nil {
						t.Errorf("CharDelete(%s) error: %v", id, delErr)
					}
				}
			}
		}(w)
	}

	// 并发后台保存与回收
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 15 {
			if saveErr := am.CheckForSave(); saveErr != nil {
				t.Errorf("CheckForSave error: %v", saveErr)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 15 {
			if freeErr := am.CheckAndFreeUnused(); freeErr != nil {
				t.Errorf("CheckAndFreeUnused error: %v", freeErr)
			}
		}
	}()

	wg.Wait()
}
