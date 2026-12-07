//nolint:testpackage
package dice

import (
	"encoding/json"
	"testing"
	"testing/synctest"

	"sealdice-core/dice/service"
	"sealdice-core/model"
	"sealdice-core/utils/constant"
)

func TestForwardLogRestoresLegacySelectionOnce(t *testing.T) {
	op := newLogAliasTestDB(t)
	db := op.GetLogDB(constant.WRITE)
	for marker, on := range map[string]bool{"recording": true, "paused": false} {
		t.Run(marker, func(t *testing.T) {
			ctx := &MsgContext{Dice: &Dice{DBOperator: op}, Group: &GroupInfo{GroupID: marker, LogCurName: "普通日志", LogOn: true}}
			archive := model.LogInfo{GroupID: service.ForwardLogGroup(marker), Name: "旧日志", Extra: &marker}
			if err := db.Create(&archive).Error; err != nil {
				t.Fatal(err)
			}
			want := forwardLogState{ID: archive.ID, On: on}
			got, err := ctx.getForwardLogState()
			if err != nil || got != want {
				t.Fatalf("legacy selection = %+v, err %v, want %+v", got, err, want)
			}
			for _, saved := range []forwardLogState{want, {}} {
				ctx.setForwardLog(saved.ID, saved.On)
				data, err := json.Marshal(ctx.Group)
				if err != nil {
					t.Fatal(err)
				}
				ctx.Group = new(GroupInfo)
				if err = json.Unmarshal(data, ctx.Group); err != nil {
					t.Fatal(err)
				}
				restored, err := ctx.getForwardLogState()
				if err != nil || restored != saved || ctx.Group.LogCurName != "普通日志" || !ctx.Group.LogOn {
					t.Fatalf("restored selection = %+v, err %v, ordinary log = %q/%t", restored, err, ctx.Group.LogCurName, ctx.Group.LogOn)
				}
			}
		})
	}
}

type logFWTestAdapter struct{ *mockPlatformAdapter }

func (*logFWTestAdapter) requestLogFW(string, map[string]any) ([]byte, error) {
	panic("unexpected platform request")
}

func TestLogFWUnnamedNewInSameSecond(t *testing.T) {
	op := newLogAliasTestDB(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := &MsgContext{
			Dice:     &Dice{DBOperator: op},
			Group:    &GroupInfo{GroupID: "QQ-Group:10001"},
			EndPoint: &EndPointInfo{Adapter: &logFWTestAdapter{}},
		}
		newArchive := func() *model.LogInfo {
			t.Helper()
			if _, err := runLogFWCommand(ctx, &Message{}, "new", ""); err != nil {
				t.Fatal(err)
			}
			log, err := service.LogGetByID(op, ctx.Group.forwardLog.Load().ID)
			if err != nil {
				t.Fatal(err)
			}
			return log
		}

		first := newArchive()
		if err := service.AppendForwardLog(op, first, "forward-1", []model.LogOneItem{{Message: "first"}}); err != nil {
			t.Fatal(err)
		}
		if second := newArchive(); second.Name == first.Name {
			t.Errorf("both unnamed commands selected %q", first.Name)
		}
		rows, err := service.ForwardLogGetAllLines(op, first.GroupID, first.Name)
		if err != nil || len(rows) != 1 || rows[0].Message != "first" {
			t.Fatalf("first archive %q: got %v, err %v", first.Name, rows, err)
		}
	})
}

func TestLogFWCommandArrivalOrder(t *testing.T) {
	d, ep, adapter, _ := newExecuteNewTestDice(t)
	ep.Adapter = &logFWTestAdapter{adapter}
	if err := d.DBOperator.GetLogDB(constant.WRITE).AutoMigrate(&model.LogInfo{}, &model.LogOneItem{}); err != nil {
		t.Fatal(err)
	}
	const groupID, sender = "QQ-Group:10001", "QQ:20002"
	forward := func(body string) {
		receiveLogFW(ep, newGroupMsg(groupID, sender, ""), body, func() ([]model.LogOneItem, error) {
			return []model.LogOneItem{{Message: body}}, nil
		})
	}
	// Hold the queue until both command dispatch paths and all forwards have arrived.
	group := SetBotOnAtGroup(&MsgContext{Dice: d, Session: d.ImSession, EndPoint: ep}, groupID)
	release := make(chan struct{})
	group.logFWQueue.submit(d, func() { <-release })
	d.ImSession.ExecuteNew(ep, newGroupMsg(groupID, sender, ".logfw new A"))
	forward("first")
	d.ImSession.Execute(ep, newGroupMsg(groupID, sender, ".logfw off"), false)
	forward("paused")
	d.ImSession.Execute(ep, newGroupMsg(groupID, sender, ".logfw new B"), false)
	forward("last")
	close(release)
	waitForTestMessageTasks(t, d)
	for name, want := range map[string]string{"A": "first", "B": "last"} {
		rows, err := service.ForwardLogGetAllLines(d.DBOperator, service.ForwardLogGroup(groupID), name)
		if err != nil || len(rows) != 1 || rows[0].Message != want {
			t.Fatalf("log %s: expected only %q, got %v, err %v", name, want, rows, err)
		}
	}
}
