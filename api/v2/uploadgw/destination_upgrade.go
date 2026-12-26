package uploadgw

import (
	"context"
	"net/http"
	"runtime"
	"strings"

	tusd "github.com/tus/tusd/v2/pkg/handler"

	"sealdice-core/dice"
)

const ModuleUpgrade = "upgrade"

// upgradeDestination 收养原 /sd-api/v2/base-setting/upgrade 的语义：
// 通过 tus 分片上传并校验 SHA-256 后，原子写入固件升级包并触发更新。
type upgradeDestination struct {
	dm *dice.DiceManager
}

func (d *upgradeDestination) checkPreconditions() error {
	if d.dm == nil || d.dm.UpdateSealdiceByFile == nil {
		return tusd.NewError("ERR_UPGRADE_NOT_READY", "骰子没有正确初始化，无法使用此功能", http.StatusInternalServerError)
	}
	if d.dm.ContainerMode {
		return tusd.NewError("ERR_CONTAINER_MODE", "容器模式下禁止更新，请手动拉取最新镜像", http.StatusBadRequest)
	}
	if !d.dm.HasUIPassword() {
		return tusd.NewError("ERR_UI_PASSWORD_REQUIRED", "请先设置 WebUI 访问密码后再使用固件升级功能", http.StatusForbidden)
	}
	return nil
}

func isAllowedUpgradeFilename(filename string) bool {
	lower := strings.ToLower(filename)
	if runtime.GOOS == "windows" {
		return strings.HasSuffix(lower, ".zip")
	}
	return strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz")
}

func (d *upgradeDestination) Validate(meta map[string]string, size int64) error {
	if err := d.checkPreconditions(); err != nil {
		return err
	}
	filename := sanitizeFilename(meta[MetaFilename])
	if filename == "" {
		return tusd.NewError("ERR_INVALID_FILENAME", "文件名不能为空", http.StatusBadRequest)
	}
	if size <= 0 {
		return tusd.NewError("ERR_EMPTY_FILE", "固件升级包不能为空", http.StatusBadRequest)
	}
	if !isAllowedUpgradeFilename(filename) {
		return tusd.NewError("ERR_INVALID_FILE_TYPE", "仅支持与当前系统匹配的固件压缩包（Windows 为 .zip，Linux/macOS 为 .tar.gz/.tgz）", http.StatusBadRequest)
	}
	return nil
}

func (d *upgradeDestination) Install(_ context.Context, stagedPath string, _ map[string]string) error {
	if err := d.checkPreconditions(); err != nil {
		return err
	}
	if !d.dm.TryBeginUpgrade() {
		return tusd.NewError("ERR_UPGRADE_IN_PROGRESS", "已有固件升级正在进行中，请稍后再试", http.StatusConflict)
	}
	upgradingStarted := false
	defer func() {
		if !upgradingStarted {
			d.dm.EndUpgrade()
		}
	}()

	target := "./new_package.tar.gz"
	if runtime.GOOS == "windows" {
		target = "./new_package.zip"
	}
	if err := installFileAtomic(stagedPath, target); err != nil {
		return tusd.NewError("ERR_INSTALL_FAILED", "写入固件升级包失败", http.StatusInternalServerError)
	}
	upgradingStarted = true
	go func(path string) {
		if !d.dm.UpdateSealdiceByFile(path) {
			d.dm.EndUpgrade()
			if inst := d.dm.GetDice(); inst != nil && inst.Logger != nil {
				inst.Logger.Error("更新骰子失败")
			}
		}
	}(target)
	return nil
}
