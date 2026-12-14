package dice

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	ds "github.com/sealdice/dicescript"
	"go.uber.org/zap"

	"sealdice-core/dice/service"
	"sealdice-core/logger"
	"sealdice-core/model"
	"sealdice-core/utils/constant"
	"sealdice-core/utils/dboperator/engine"
)

const (
	attrsKeyStripeCount     = 64
	defaultAttrsIdleTimeout = 10 * time.Minute
)

type AttrsManager struct {
	db     engine.DatabaseOperator
	logger *zap.SugaredLogger
	cancel context.CancelFunc
	wg     sync.WaitGroup
	m      SyncMap[string, *AttributesItem]

	// 锁序：persistMu (Level 1) -> keyStripes[i] (Level 2) -> AttributesItem.mu (Level 3)
	persistMu  sync.Mutex
	keyStripes [attrsKeyStripeCount]sync.Mutex

	// 测试钩子（生产环境保持 nil，使用默认实现）
	idleTimeout   time.Duration
	batchUpsertFn func(operator engine.DatabaseOperator, saveList []*service.AttributesBatchUpsertModel) error
	putByIDFn     func(operator engine.DatabaseOperator, id string, data []byte, name, sheetType string) error
	getByIDFn     func(operator engine.DatabaseOperator, id string) (*model.AttributesItemModel, error)
	deleteByIDFn  func(operator engine.DatabaseOperator, id string) error
}

func (am *AttrsManager) keyStripeIndex(id string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return h.Sum32() % attrsKeyStripeCount
}

func (am *AttrsManager) keyLock(id string) *sync.Mutex {
	return &am.keyStripes[am.keyStripeIndex(id)]
}

func (am *AttrsManager) lockTwoKeys(id1, id2 string) func() {
	s1 := am.keyStripeIndex(id1)
	s2 := am.keyStripeIndex(id2)
	if s1 == s2 {
		am.keyStripes[s1].Lock()
		return func() { am.keyStripes[s1].Unlock() }
	}
	if s1 > s2 {
		s1, s2 = s2, s1
	}
	am.keyStripes[s1].Lock()
	am.keyStripes[s2].Lock()
	return func() {
		am.keyStripes[s2].Unlock()
		am.keyStripes[s1].Unlock()
	}
}

func (am *AttrsManager) getIdleTimeout() time.Duration {
	if am.idleTimeout > 0 {
		return am.idleTimeout
	}
	return defaultAttrsIdleTimeout
}

func (am *AttrsManager) requireWriteDB() error {
	if am.db == nil || am.db.GetDataDB(constant.WRITE) == nil {
		return errors.New("数据库尚未初始化")
	}
	return nil
}

func (am *AttrsManager) batchUpsert(saveList []*service.AttributesBatchUpsertModel) error {
	if am.batchUpsertFn != nil {
		return am.batchUpsertFn(am.db, saveList)
	}
	if err := am.requireWriteDB(); err != nil {
		return err
	}
	return service.AttrsPutsByIDBatch(am.db, saveList)
}

func (am *AttrsManager) getByID(id string) (*model.AttributesItemModel, error) {
	if am.getByIDFn != nil {
		return am.getByIDFn(am.db, id)
	}
	return service.AttrsGetById(am.db, id)
}

func (am *AttrsManager) deleteByID(id string) error {
	if am.deleteByIDFn != nil {
		return am.deleteByIDFn(am.db, id)
	}
	if err := am.requireWriteDB(); err != nil {
		return err
	}
	return service.AttrsDeleteById(am.db, id)
}

func (am *AttrsManager) Stop() {
	logger.M().Info("结束数据库保存程序...")
	am.cancel()
	am.wg.Wait()
}

// LoadByCtx 获取当前角色，如有绑定，则获取绑定的角色，若无绑定，获取群内默认卡
func (am *AttrsManager) LoadByCtx(ctx *MsgContext) (*AttributesItem, error) {
	// 如果是兼容性测试环境，跳过绑定查询以避免不必要的数据库操作
	if ctx.IsCompatibilityTest {
		return am.LoadByIdDirect(ctx.Group.GroupID, ctx.Player.UserID)
	}
	return am.Load(ctx.Group.GroupID, ctx.Player.UserID)
}

func (am *AttrsManager) Load(groupId string, userId string) (*AttributesItem, error) {
	userId = am.UIDConvert(userId)

	// 组装当前群-用户的id
	gid := fmt.Sprintf("%s-%s", groupId, userId)

	//	1. 首先获取当前群+用户所绑定的卡
	// 绑定卡的id是nanoid
	id, err := service.AttrsGetBindingSheetIdByGroupId(am.db, gid)
	if err != nil {
		return nil, err
	}

	// 2. 如果取不到，那么取用户在当前群的默认卡
	if id == "" {
		id = gid
	}

	return am.LoadById(id)
}

// LoadByIdDirect 直接使用组合ID加载数据，跳过绑定查询（用于兼容性测试）
func (am *AttrsManager) LoadByIdDirect(groupId string, userId string) (*AttributesItem, error) {
	userId = am.UIDConvert(userId)
	// 直接使用组合ID，跳过绑定查询
	id := fmt.Sprintf("%s-%s", groupId, userId)
	return am.LoadById(id)
}

func (am *AttrsManager) UIDConvert(userId string) string {
	// 如果存在一个虚拟id，那么返回虚拟id，不存在原样返回
	return userId
}

func (am *AttrsManager) GetCharacterList(userId string) ([]*model.AttributesItemModel, error) {
	userId = am.UIDConvert(userId)
	lst, err := service.AttrsGetCharacterListByUserId(am.db, userId)
	if err != nil {
		return nil, err
	}
	return lst, err
}

func (am *AttrsManager) CharNew(userId string, name string, sheetType string) (*model.AttributesItemModel, error) {
	userId = am.UIDConvert(userId)
	dict := &ds.ValueMap{}
	// dict.Store("$sheetType", ds.NewStrVal(sheetType))
	json, err := ds.NewDictVal(dict).V().ToJSON()
	if err != nil {
		return nil, err
	}

	return service.AttrsNewItem(am.db, &model.AttributesItemModel{
		Name:      name,
		OwnerId:   userId,
		AttrsType: "character",
		SheetType: sheetType,
		Data:      json,
	})
}

func (am *AttrsManager) CharDelete(id string) error {
	am.persistMu.Lock()
	defer am.persistMu.Unlock()

	keyMu := am.keyLock(id)
	keyMu.Lock()
	defer keyMu.Unlock()

	if err := am.deleteByID(id); err != nil {
		return err
	}
	// 标记已驱逐并从缓存移除，防止并发读/保存复活已删除角色卡。
	if item, ok := am.m.Load(id); ok && item != nil {
		item.markEvicted()
	}
	am.m.Delete(id)
	return nil
}

// SaveItem 在持久化互斥锁保护下立即落盘单张角色卡，避免与定时批量保存或删除乱序覆写。
func (am *AttrsManager) SaveItem(item *AttributesItem) error {
	if item == nil {
		return nil
	}
	if am.putByIDFn == nil {
		if err := am.requireWriteDB(); err != nil {
			return err
		}
	}
	am.persistMu.Lock()
	defer am.persistMu.Unlock()

	if item.isEvicted() {
		return nil
	}
	itemID := item.GetID()
	if cur, ok := am.m.Load(itemID); !ok || cur != item {
		return nil
	}
	return item.saveToDBWithErr(am.db, am.putByIDFn)
}

// SyncCachedCharacterName 在持久化与分片锁协调下同步单条缓存角色名，避免与在途保存竞态。
func (am *AttrsManager) SyncCachedCharacterName(id, name string) {
	if am == nil || id == "" {
		return
	}
	am.persistMu.Lock()
	defer am.persistMu.Unlock()

	keyMu := am.keyLock(id)
	keyMu.Lock()
	defer keyMu.Unlock()

	if item, ok := am.m.Load(id); ok && item != nil {
		item.SyncNameSaved(name)
	}
}

// MigrateCachedEntries 在持久化与分片锁协调下执行身份迁移期间的缓存名称同步与键迁移，
// 防止覆盖目标新 ID 上已并发加载的新条目，并使迁移前的在途快照版本号失效。
func (am *AttrsManager) MigrateCachedEntries(characterNames map[string]string, renameFn func(oldID string) string) {
	if am == nil {
		return
	}
	am.persistMu.Lock()
	defer am.persistMu.Unlock()

	type moveEntry struct {
		oldID string
		newID string
		item  *AttributesItem
	}
	var moves []moveEntry
	var nameIDs []string
	am.m.Range(func(id string, item *AttributesItem) bool {
		if item == nil {
			return true
		}
		if _, ok := characterNames[id]; ok {
			nameIDs = append(nameIDs, id)
		}
		if renameFn != nil {
			if newID := renameFn(id); newID != "" && newID != id {
				moves = append(moves, moveEntry{oldID: id, newID: newID, item: item})
			}
		}
		return true
	})

	for _, id := range nameIDs {
		newName, ok := characterNames[id]
		if !ok {
			continue
		}
		keyMu := am.keyLock(id)
		keyMu.Lock()
		if item, exists := am.m.Load(id); exists && item != nil {
			item.SyncNameSaved(newName)
		}
		keyMu.Unlock()
	}

	for _, entry := range moves {
		unlock := am.lockTwoKeys(entry.oldID, entry.newID)
		curOld, ok := am.m.Load(entry.oldID)
		if ok && curOld == entry.item {
			if curNew, existsNew := am.m.Load(entry.newID); existsNew && curNew != nil && curNew != curOld {
				// 目标新 ID 已有活跃缓存条目，不覆盖新条目，仅淘汰旧键。
				curOld.markEvicted()
				am.m.Delete(entry.oldID)
			} else {
				am.m.Delete(entry.oldID)
				curOld.SetID(entry.newID)
				am.m.Store(entry.newID, curOld)
			}
		}
		unlock()
	}
}

// LoadById 数据加载，负责以下数据
// 1. 群内用户的默认卡(id格式为：群id:用户id)
// 2. 用户创建出的角色卡（指定id）
// 3. 群属性(id为群id)
// 4. 用户全局属性
func (am *AttrsManager) LoadById(id string) (*AttributesItem, error) {
	// 1. 热路径：若缓存存在且未被驱逐，直接刷新访问时间并返回共享实例。
	if i, exists := am.m.Load(id); exists && i != nil {
		if i.touchIfLive(time.Now().Unix()) {
			return i, nil
		}
	}

	// 2. 慢路径：按角色 ID 分片加锁，防止并发未命中时重复查库并相互覆盖缓存对象。
	keyMu := am.keyLock(id)
	keyMu.Lock()
	defer keyMu.Unlock()

	if i, exists := am.m.Load(id); exists && i != nil {
		if i.touchIfLive(time.Now().Unix()) {
			return i, nil
		}
	}

	// 从新数据库加载
	data, err := am.getByID(id)
	if err == nil {
		if data != nil && data.IsDataExists() {
			var v *ds.VMValue
			v, err = ds.VMValueFromJSON(data.Data)
			if err != nil {
				return nil, err
			}
			if dd, ok := v.ReadDictData(); ok {
				if dd.Dict == nil {
					dd.Dict = &ds.ValueMap{}
				}
				i := &AttributesItem{
					manager:      am,
					ID:           id,
					valueMap:     dd.Dict,
					Name:         data.Name,
					SheetType:    data.SheetType,
					LastUsedTime: time.Now().Unix(),
					IsSaved:      true,
				}
				am.m.Store(id, i)
				return i, nil
			}
			return nil, errors.New("角色数据类型不正确")
		}
	}
	// 之前 else 是读不出时返回报错
	// return nil, err
	// 改为创建新数据集。因为遇到一个特别案例：因为clr前会读取当前角色数据，因为读不出来所以无法st clr
	// 从而永久卡死

	// 3. 创建一个新的
	// 注: 缺 created_at、updated_at、sheet_type、owner_id、is_hidden、nickname等各项
	// 可能需要ctx了
	now := time.Now().Unix()
	i := &AttributesItem{
		manager:          am,
		ID:               id,
		valueMap:         &ds.ValueMap{},
		LastModifiedTime: now,
		LastUsedTime:     now,
		IsSaved:          false,
		revision:         1,
	}
	am.m.Store(id, i)
	return i, nil
}

func (am *AttrsManager) Init(d *Dice) {
	am.db = d.DBOperator
	am.logger = d.Logger
	// 创建一个 context 用于取消 goroutine
	ctx, cancel := context.WithCancel(context.Background())
	// 启动后台定时任务
	am.wg.Add(1)
	go func() {
		defer am.wg.Done()
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				// 检测到取消信号，执行最后一次保存后退出
				d.Logger.Info("正在执行最后一次数据保存...")
				if err := am.CheckForSave(); err != nil {
					d.Logger.Errorf("最终数据保存失败: %v", err)
				}
				return
			case <-ticker.C:
				// 定时执行保存和清理任务
				if err := am.CheckForSave(); err != nil {
					d.Logger.Errorf("数据库保存程序出错: %v", err)
				}
				if err := am.CheckAndFreeUnused(); err != nil {
					d.Logger.Errorf("数据库保存-清理程序出错: %v", err)
				}
			}
		}
	}()
	am.cancel = cancel
}

func (am *AttrsManager) CheckForSave() error {
	log := logger.M()
	if am.batchUpsertFn == nil {
		if err := am.requireWriteDB(); err != nil {
			return err
		}
	}

	am.persistMu.Lock()
	defer am.persistMu.Unlock()

	type pendingSave struct {
		key  string
		item *AttributesItem
		rev  uint64
	}
	var resultList []*service.AttributesBatchUpsertModel
	var pending []pendingSave
	am.m.Range(func(key string, value *AttributesItem) bool {
		if value == nil {
			return true
		}
		saveModel, snapRev, needSave, err := value.snapshotForSave()
		if err != nil {
			// 打印日志
			log.Errorf("定期写入用户数据出错(获取批量保存模型): %v", err)
			return true
		}
		if !needSave {
			return true
		}
		pending = append(pending, pendingSave{
			key:  key,
			item: value,
			rev:  snapRev,
		})
		resultList = append(resultList, saveModel)
		return true
	})
	// 整体落盘
	if len(resultList) == 0 {
		return nil
	}

	if err := am.batchUpsert(resultList); err != nil {
		log.Errorf("定期写入用户数据出错(批量保存): %v", err)
		return err
	}
	for _, entry := range pending {
		// 仅当缓存中仍是同一对象且版本号未变更时才标记为已保存，避免覆盖写库期间的新修改。
		cur, ok := am.m.Load(entry.key)
		if !ok || cur != entry.item {
			continue
		}
		entry.item.markSavedIfRevision(entry.rev)
	}
	// 输出日志本次落盘了几个数据

	return nil
}

// CheckAndFreeUnused 此函数会被定期调用，释放最近不用的对象
func (am *AttrsManager) CheckAndFreeUnused() error {
	log := logger.M()
	if am.batchUpsertFn == nil {
		if err := am.requireWriteDB(); err != nil {
			return err
		}
	}

	am.persistMu.Lock()
	defer am.persistMu.Unlock()

	type evictCandidate struct {
		key      string
		item     *AttributesItem
		rev      uint64
		touchSeq uint64
		hadSave  bool
	}
	idleTTL := am.getIdleTimeout()
	currentTime := time.Now()
	var candidates []evictCandidate
	var resultList []*service.AttributesBatchUpsertModel
	am.m.Range(func(key string, value *AttributesItem) bool {
		if value == nil {
			return true
		}
		saveModel, snapRev, snapTouchSeq, eligible, needSave, err := value.snapshotForEvict(currentTime, idleTTL)
		if err != nil {
			// 打印日志
			log.Errorf("定期清理用户数据出错(获取批量保存模型): %v", err)
			return true
		}
		if !eligible {
			return true
		}
		candidates = append(candidates, evictCandidate{
			key:      key,
			item:     value,
			rev:      snapRev,
			touchSeq: snapTouchSeq,
			hadSave:  needSave,
		})
		if needSave && saveModel != nil {
			resultList = append(resultList, saveModel)
		}
		return true
	})

	if len(candidates) == 0 {
		return nil
	}

	// 有脏数据时先整体落盘，写库失败则不驱逐任何缓存对象。
	if len(resultList) > 0 {
		if err := am.batchUpsert(resultList); err != nil {
			log.Errorf("定期清理写入用户数据出错(批量保存): %v", err)
			return err
		}
	}

	evictCheckTime := time.Now()
	for _, entry := range candidates {
		keyMu := am.keyLock(entry.key)
		keyMu.Lock()
		cur, ok := am.m.Load(entry.key)
		if ok && cur == entry.item {
			if entry.item.tryEvict(entry.rev, entry.touchSeq, entry.hadSave, evictCheckTime, idleTTL) {
				am.m.Delete(entry.key)
			}
		}
		keyMu.Unlock()
	}
	return nil
}

func (am *AttrsManager) CharBind(charId string, groupId string, userId string) error {
	userId = am.UIDConvert(userId)
	id := fmt.Sprintf("%s-%s", groupId, userId)
	return service.AttrsBindCharacter(am.db, charId, id)
}

// CharGetBindingId 获取当前群绑定的角色ID
func (am *AttrsManager) CharGetBindingId(groupId string, userId string) (string, error) {
	userId = am.UIDConvert(userId)
	id := fmt.Sprintf("%s-%s", groupId, userId)
	return service.AttrsGetBindingSheetIdByGroupId(am.db, id)
}

func (am *AttrsManager) CharIdGetByName(userId string, name string) (string, error) {
	return service.AttrsGetIdByUidAndName(am.db, userId, name)
}

func (am *AttrsManager) CharCheckExists(userId string, name string) bool {
	id, _ := am.CharIdGetByName(userId, name)
	return id != ""
}

func (am *AttrsManager) CharGetBindingGroupIdList(id string) []string {
	all, err := service.AttrsCharGetBindingList(am.db, id)
	if err != nil {
		return []string{}
	}
	// 只要群号
	for i, v := range all {
		a, b, _ := UnpackGroupUserId(v)
		if b != "" {
			all[i] = a
		} else {
			all[i] = b
		}
	}
	return all
}

func (am *AttrsManager) CharUnbindAll(id string) []string {
	all := am.CharGetBindingGroupIdList(id)
	_, err := service.AttrsCharUnbindAll(am.db, id)
	if err != nil {
		return []string{}
	}
	return all
}

// AttributesItem 这是一个人物卡对象
type AttributesItem struct {
	mu       sync.RWMutex
	manager  *AttrsManager
	revision uint64 // 每次有效修改单调递增，用于保存成功后条件清除脏状态
	touchSeq uint64 // 每次读取、命中或修改单调递增，防止回收误驱逐活跃对象
	evicted  bool   // 已从缓存驱逐或删除

	ID               string
	valueMap         *ds.ValueMap // SyncMap[string, *ds.VMValue] 这种类型更好吗？我得确认一下js兼容性
	LastModifiedTime int64        // 上次修改时间
	LastUsedTime     int64        // 上次使用时间
	IsSaved          bool
	Name             string
	SheetType        string
}

func (i *AttributesItem) ensureValueMapLocked() *ds.ValueMap {
	if i.valueMap == nil {
		i.valueMap = &ds.ValueMap{}
	}
	return i.valueMap
}

func (i *AttributesItem) touchIfLive(now int64) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.evicted {
		return false
	}
	i.LastUsedTime = now
	i.touchSeq++
	return true
}

func (i *AttributesItem) markEvicted() {
	i.mu.Lock()
	i.evicted = true
	i.mu.Unlock()
}

func (i *AttributesItem) isEvicted() bool {
	i.mu.RLock()
	evicted := i.evicted
	i.mu.RUnlock()
	return evicted
}

// IsSavedSnapshot 并发安全读取当前是否已保存状态。
func (i *AttributesItem) IsSavedSnapshot() bool {
	i.mu.RLock()
	saved := i.IsSaved
	i.mu.RUnlock()
	return saved
}

// MarkSaved 并发安全标记当前对象已保存，并递增版本号使在途旧快照失效。
func (i *AttributesItem) MarkSaved() {
	i.mu.Lock()
	i.revision++
	i.IsSaved = true
	i.mu.Unlock()
}

// SyncNameSaved 并发安全同步已落盘的角色名称并保持已保存状态（用于数据迁移），同时递增版本号使旧快照失效。
func (i *AttributesItem) SyncNameSaved(name string) {
	i.mu.Lock()
	if !i.evicted {
		i.Name = name
		i.revision++
		i.IsSaved = true
	}
	i.mu.Unlock()
}

// GetID 并发安全读取角色卡 ID。
func (i *AttributesItem) GetID() string {
	i.mu.RLock()
	id := i.ID
	i.mu.RUnlock()
	return id
}

func (i *AttributesItem) getManager() *AttrsManager {
	i.mu.RLock()
	mgr := i.manager
	i.mu.RUnlock()
	return mgr
}

// GetMeta 并发安全读取角色卡名称与规则类型。
func (i *AttributesItem) GetMeta() (string, string) {
	i.mu.RLock()
	name, sheetType := i.Name, i.SheetType
	i.mu.RUnlock()
	return name, sheetType
}

// GetName 并发安全读取角色卡名称。
func (i *AttributesItem) GetName() string {
	i.mu.RLock()
	name := i.Name
	i.mu.RUnlock()
	return name
}

// GetSheetType 并发安全读取角色卡规则类型。
func (i *AttributesItem) GetSheetType() string {
	i.mu.RLock()
	sheetType := i.SheetType
	i.mu.RUnlock()
	return sheetType
}

// SetID 并发安全更新角色卡 ID（用于数据迁移），同时递增版本号使旧快照失效。
func (i *AttributesItem) SetID(id string) {
	i.mu.Lock()
	i.ID = id
	i.revision++
	i.mu.Unlock()
}

// SetName 并发安全修改角色名称并标记待保存。
func (i *AttributesItem) SetName(name string) {
	now := time.Now().Unix()
	i.mu.Lock()
	i.Name = name
	i.LastModifiedTime = now
	i.LastUsedTime = now
	i.IsSaved = false
	i.revision++
	i.touchSeq++
	i.mu.Unlock()
}

// SetMeta 并发安全同时修改角色名称与规则类型并标记待保存。
func (i *AttributesItem) SetMeta(name, sheetType string) {
	now := time.Now().Unix()
	i.mu.Lock()
	i.Name = name
	i.SheetType = sheetType
	i.LastModifiedTime = now
	i.LastUsedTime = now
	i.IsSaved = false
	i.revision++
	i.touchSeq++
	i.mu.Unlock()
}

func (i *AttributesItem) snapshotAllLocked() (*service.AttributesBatchUpsertModel, uint64, error) {
	rawData, err := ds.NewDictVal(i.valueMap).V().ToJSON()
	if err != nil {
		return nil, 0, err
	}
	return &service.AttributesBatchUpsertModel{
		Id:        i.ID,
		Data:      rawData,
		Name:      i.Name,
		SheetType: i.SheetType,
	}, i.revision, nil
}

func (i *AttributesItem) snapshotForSave() (*service.AttributesBatchUpsertModel, uint64, bool, error) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.evicted || i.IsSaved {
		return nil, 0, false, nil
	}
	saveModel, snapRev, err := i.snapshotAllLocked()
	if err != nil {
		return nil, 0, false, err
	}
	return saveModel, snapRev, true, nil
}

func (i *AttributesItem) snapshotForEvict(now time.Time, idleTTL time.Duration) (*service.AttributesBatchUpsertModel, uint64, uint64, bool, bool, error) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.evicted {
		return nil, 0, 0, false, false, nil
	}
	lastUsedTime := time.Unix(i.LastUsedTime, 0)
	lastModifiedTime := time.Unix(i.LastModifiedTime, 0)
	// 当且仅当上次修改时间超过闲置阈值，且上次使用时间超过闲置阈值的数据才会被释放。
	if now.Sub(lastUsedTime) <= idleTTL || now.Sub(lastModifiedTime) <= idleTTL {
		return nil, 0, 0, false, false, nil
	}
	snapRev := i.revision
	snapTouchSeq := i.touchSeq
	if i.IsSaved {
		return nil, snapRev, snapTouchSeq, true, false, nil
	}
	saveModel, _, err := i.snapshotAllLocked()
	if err != nil {
		return nil, 0, 0, false, false, err
	}
	return saveModel, snapRev, snapTouchSeq, true, true, nil
}

func (i *AttributesItem) markSavedIfRevision(snapRev uint64) {
	i.mu.Lock()
	if !i.evicted && i.revision == snapRev {
		i.IsSaved = true
	}
	i.mu.Unlock()
}

func (i *AttributesItem) tryEvict(snapRev uint64, snapTouchSeq uint64, hadSave bool, now time.Time, idleTTL time.Duration) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.evicted {
		return false
	}
	if hadSave && i.revision == snapRev {
		i.IsSaved = true
	}
	if i.revision != snapRev || i.touchSeq != snapTouchSeq || !i.IsSaved {
		return false
	}
	lastUsedTime := time.Unix(i.LastUsedTime, 0)
	lastModifiedTime := time.Unix(i.LastModifiedTime, 0)
	if now.Sub(lastUsedTime) <= idleTTL || now.Sub(lastModifiedTime) <= idleTTL {
		return false
	}
	i.evicted = true
	return true
}

func (i *AttributesItem) saveToDBWithErr(db engine.DatabaseOperator, putFn func(engine.DatabaseOperator, string, []byte, string, string) error) error {
	if putFn == nil && (db == nil || db.GetDataDB(constant.WRITE) == nil) {
		return errors.New("数据库尚未初始化")
	}
	i.mu.RLock()
	if i.evicted {
		i.mu.RUnlock()
		return nil
	}
	saveModel, snapRev, err := i.snapshotAllLocked()
	i.mu.RUnlock()
	if err != nil {
		return err
	}
	if putFn != nil {
		err = putFn(db, saveModel.Id, saveModel.Data, saveModel.Name, saveModel.SheetType)
	} else {
		err = service.AttrsPutById(db, saveModel.Id, saveModel.Data, saveModel.Name, saveModel.SheetType)
	}
	if err != nil {
		return err
	}
	i.markSavedIfRevision(snapRev)
	return nil
}

func (i *AttributesItem) SaveToDB(db engine.DatabaseOperator) {
	// 若对象归属于 AttrsManager 且指向同一数据库，经由 SaveItem 统一走 persistMu 与缓存身份校验，
	// 避免与定时批量保存或 CharDelete 竞态覆盖/复活。
	if mgr := i.getManager(); mgr != nil && (db == mgr.db || mgr.putByIDFn != nil) {
		if err := mgr.SaveItem(i); err != nil {
			logger.M().Error("保存数据失败", err.Error())
		}
		return
	}
	// 使用事务写入
	if err := i.saveToDBWithErr(db, nil); err != nil {
		logger.M().Error("保存数据失败", err.Error())
	}
}

func (i *AttributesItem) GetBatchSaveModel() (*service.AttributesBatchUpsertModel, error) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	saveModel, _, err := i.snapshotAllLocked()
	return saveModel, err
}

func (i *AttributesItem) loadValueMap() *ds.ValueMap {
	i.mu.RLock()
	vm := i.valueMap
	i.mu.RUnlock()
	return vm
}

func (i *AttributesItem) Load(name string) *ds.VMValue {
	now := time.Now().Unix()
	i.mu.Lock()
	vm := i.valueMap
	i.LastUsedTime = now
	i.touchSeq++
	i.mu.Unlock()
	if vm == nil {
		return nil
	}
	v, _ := vm.Load(name)
	return v
}

func (i *AttributesItem) LoadX(name string) (*ds.VMValue, bool) {
	now := time.Now().Unix()
	i.mu.Lock()
	vm := i.valueMap
	i.LastUsedTime = now
	i.touchSeq++
	i.mu.Unlock()
	if vm == nil {
		return nil, false
	}
	return vm.Load(name)
}

func (i *AttributesItem) Delete(name string) {
	now := time.Now().Unix()
	i.mu.Lock()
	if i.valueMap == nil {
		i.mu.Unlock()
		return
	}
	if _, existed := i.valueMap.LoadAndDelete(name); !existed {
		i.mu.Unlock()
		return
	}
	i.LastModifiedTime = now
	i.revision++
	i.touchSeq++
	i.mu.Unlock()
}

func (i *AttributesItem) SetModified() {
	now := time.Now().Unix()
	i.mu.Lock()
	i.LastModifiedTime = now
	i.IsSaved = false
	i.revision++
	i.touchSeq++
	i.mu.Unlock()
}

func (i *AttributesItem) Store(name string, value *ds.VMValue) {
	now := time.Now().Unix()
	i.mu.Lock()
	i.ensureValueMapLocked().Store(name, value)
	i.LastModifiedTime = now
	i.LastUsedTime = now
	i.IsSaved = false
	i.revision++
	i.touchSeq++
	i.mu.Unlock()
}

func (i *AttributesItem) Clear() int {
	now := time.Now().Unix()
	i.mu.Lock()
	vm := i.ensureValueMapLocked()
	size := vm.Length()
	vm.Clear()
	i.LastModifiedTime = now
	i.IsSaved = false
	i.revision++
	i.touchSeq++
	i.mu.Unlock()
	return size
}

func (i *AttributesItem) ToArrayKeys() []*ds.VMValue {
	vm := i.loadValueMap()
	if vm == nil {
		return nil
	}
	var items []*ds.VMValue
	vm.Range(func(key string, value *ds.VMValue) bool {
		items = append(items, ds.NewStrVal(key))
		return true
	})
	return items
}

func (i *AttributesItem) ToArrayValues() []*ds.VMValue {
	vm := i.loadValueMap()
	if vm == nil {
		return nil
	}
	var items []*ds.VMValue
	vm.Range(func(key string, value *ds.VMValue) bool {
		items = append(items, value)
		return true
	})
	return items
}

func (i *AttributesItem) ToArrayItems() []*ds.VMValue {
	vm := i.loadValueMap()
	if vm == nil {
		return nil
	}
	var items []*ds.VMValue
	vm.Range(func(key string, value *ds.VMValue) bool {
		items = append(
			items,
			ds.NewArrayVal(ds.NewStrVal(key), value),
		)
		return true
	})
	return items
}

func (i *AttributesItem) Range(f func(key string, value *ds.VMValue) bool) {
	vm := i.loadValueMap()
	if vm == nil {
		return
	}
	vm.Range(f)
}

func (i *AttributesItem) SetSheetType(system string) {
	now := time.Now().Unix()
	i.mu.Lock()
	i.SheetType = system
	i.LastModifiedTime = now
	i.IsSaved = false
	i.revision++
	i.touchSeq++
	i.mu.Unlock()
}

func (i *AttributesItem) Len() int {
	vm := i.loadValueMap()
	if vm == nil {
		return 0
	}
	return vm.Length()
}
