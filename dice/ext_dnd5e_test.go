package dice //nolint:testpackage // tests rely on unexported helpers

import (
	"strings"
	"testing"
	"time"

	"github.com/samber/lo"

	"sealdice-core/model"
	"sealdice-core/utils/constant"
)

// TestDnd5eStHpModClampsOnlyWithHpMax 验证 .st hp±N 仅在存在生命值上限时才限制结果
func TestDnd5eStHpModClampsOnlyWithHpMax(t *testing.T) {
	const (
		groupID = "QQ-Group:1864"
		userID  = "QQ:999"
	)

	tests := []struct {
		name     string
		commands []string
		want     string
	}{
		{name: "未设置hpmax时增加", commands: []string{".st hp:10", ".st hp+5"}, want: "15"},
		{name: "未设置hpmax时扣除", commands: []string{".st hp:10", ".st hp-2"}, want: "8"},
		{name: "未超过hpmax", commands: []string{".st hp:10 hpmax:20", ".st hp+5"}, want: "15"},
		{name: "超过hpmax", commands: []string{".st hp:10 hpmax:12", ".st hp+5"}, want: "12"},
		{name: "仅有hpmax的buff", commands: []string{".st hp:10", ".buff hpmax:12", ".st hp+5"}, want: "12"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, ep, _, cleanup := newExecuteNewTestDice(t)
			defer cleanup()
			if err := d.DBOperator.GetDataDB(constant.WRITE).AutoMigrate(&model.AttributesItemModel{}); err != nil {
				t.Fatalf("AutoMigrate: %v", err)
			}

			for _, command := range append([]string{".set dnd"}, tt.commands...) {
				d.ImSession.ExecuteNew(ep, newGroupMsg(groupID, userID, command))
				waitForTestMessageTasks(t, d)
			}

			attrs := lo.Must(d.AttrsManager.Load(groupID, userID))
			hp, exists := attrs.LoadX("hp")
			if !exists {
				t.Fatal("expected hp to be set")
			}
			if got := hp.ToString(); got != tt.want {
				t.Fatalf("hp = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestDnd5eAbilityCheckDetail(t *testing.T) {
	d, ep, adapter, cleanup := newExecuteNewTestDice(t)
	defer cleanup()
	if err := d.DBOperator.GetDataDB(constant.WRITE).AutoMigrate(&model.AttributesItemModel{}); err != nil {
		t.Fatal(err)
	}

	// 只核对属性检定部分，避免依赖随机的 d20 出目。
	for _, tt := range []struct{ command, want string }{
		{".set dnd", ""},
		{".st 敏捷:20 力量:10", ""},
		{".ra 敏捷+2", "5[敏捷属性值20=>调整值+5]+2"},
		{".buff 敏捷+5", ""},
		{".rc 敏捷+2", "7[敏捷属性值(20+5)=>调整值+7]+2"},
		{".buff 力量-3", ""},
		{".ra 力量", "-2[力量属性值(10-3)=>调整值-2]"},
	} {
		d.ImSession.ExecuteNew(ep, newGroupMsg("QQ-Group:969", "QQ:999", tt.command))
		waitForTestMessageTasks(t, d)
		got, ok := adapter.waitForMsg(2 * time.Second)
		if !ok {
			t.Fatalf("%s 等待回复超时", tt.command)
		}
		if tt.want != "" && !strings.Contains(got, tt.want) {
			t.Errorf("%s 回复 %q，缺少 %q", tt.command, got, tt.want)
		}
	}
}
