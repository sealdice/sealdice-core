package dice

import (
	ds "github.com/sealdice/dicescript"
)

func (ctx *MsgContext) attrsManager() *AttrsManager {
	if ctx.isolatedAttrs != nil {
		return ctx.isolatedAttrs
	}
	if ctx.Dice == nil {
		return nil
	}
	return ctx.Dice.AttrsManager
}

// newInlineScriptIsolatedContext 为独立重复脚本建立私有执行上下文。
// 脚本访问到的角色卡、个人属性与群属性由私有 AttrsManager 按需深拷贝，执行
// 结束后随上下文一起丢弃，不会写回原管理器；临时变量表也在每轮后重置。
func newInlineScriptIsolatedContext(ctx *MsgContext) (*MsgContext, *ds.ValueMap, *ds.ValueMap) {
	worker := ctx.ShallowCopy()
	worker.vm = nil

	var baselineTemp *ds.ValueMap
	if ctx.Player != nil {
		player := *ctx.Player
		worker.Player = &player
		if ctx.Player.ValueMapTemp != nil {
			baselineTemp = cloneScriptValueMap(ctx.Player.ValueMapTemp)
		}
	}

	if ctx.Dice != nil && ctx.Dice.AttrsManager != nil {
		original := ctx.Dice.AttrsManager
		worker.isolatedAttrs = &AttrsManager{
			db:       original.db,
			logger:   original.logger,
			fallback: original,
		}
	}

	worker.CreateVmIfNotExists()
	workerVM := worker.vm

	var baselineAttrs *ds.ValueMap
	if ctx.vm != nil {
		baselineAttrs = cloneScriptValueMap(ctx.vm.Attrs)
		inheritInlineScriptVMConfig(&workerVM.Config, &ctx.vm.Config)
		workerVM.RandSrc = ctx.vm.RandSrc
		// actor 的原生读写闭包绑定在 worker 上，以新创建的对象替换原对象。
		if actor, ok := workerVM.Attrs.Load("actor"); ok {
			baselineAttrs.Store("actor", actor)
		} else {
			baselineAttrs.Delete("actor")
		}
	} else {
		baselineAttrs = cloneScriptValueMap(workerVM.Attrs)
	}
	return worker, baselineAttrs, baselineTemp
}

// inheritInlineScriptVMConfig 继承模板求值的数值和行为开关，但不复制闭包：
// 父 VM 的储存、读属性等钩子仍绑定原上下文，私有工作 VM 必须保留由
// CreateVmIfNotExists 为 worker 新建的钩子。
func inheritInlineScriptVMConfig(dst, src *ds.RollConfig) {
	dst.EnableDiceWoD = src.EnableDiceWoD
	dst.EnableDiceCoC = src.EnableDiceCoC
	dst.EnableDiceFate = src.EnableDiceFate
	dst.EnableDiceDoubleCross = src.EnableDiceDoubleCross
	dst.DisableBitwiseOp = src.DisableBitwiseOp
	dst.DisableStmts = src.DisableStmts
	dst.DisableNDice = src.DisableNDice
	dst.ParseExprLimit = src.ParseExprLimit
	dst.OpCountLimit = src.OpCountLimit
	dst.DefaultDiceSideExpr = src.DefaultDiceSideExpr
	dst.PrintBytecode = src.PrintBytecode
	dst.IgnoreDiv0 = src.IgnoreDiv0
	dst.ParseErrorLanguage = src.ParseErrorLanguage
	dst.DiceMinMode = src.DiceMinMode
	dst.DiceMaxMode = src.DiceMaxMode
}

func resetInlineScriptIsolatedAttrs(ctx *MsgContext) {
	if ctx == nil || ctx.isolatedAttrs == nil {
		return
	}
	ctx.isolatedAttrs.m.Range(func(id string, _ *AttributesItem) bool {
		ctx.isolatedAttrs.m.Delete(id)
		return true
	})
}

func cloneInlineScriptAttributesItem(item *AttributesItem) *AttributesItem {
	if item == nil {
		return nil
	}
	return &AttributesItem{
		ID:               item.ID,
		valueMap:         cloneScriptValueMap(item.valueMap),
		LastModifiedTime: item.LastModifiedTime,
		LastUsedTime:     item.LastUsedTime,
		IsSaved:          item.IsSaved,
		Name:             item.Name,
		SheetType:        item.SheetType,
	}
}
