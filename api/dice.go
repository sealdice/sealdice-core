package api

import (
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"runtime"

	"github.com/labstack/echo/v4"
)

func DiceNewVersionUpload(c echo.Context) error {
	if !doAuth(c) {
		return c.JSON(http.StatusForbidden, nil)
	}
	if dm.JustForTest {
		return Success(&c, Response{
			"testMode": true,
		})
	}

	if dm.UpdateSealdiceByFile == nil {
		return Error(&c, "骰子没有正确初始化，无法使用此功能", Response{})
	}

	if dm.ContainerMode {
		return Error(&c, "容器模式下禁止更新，请手动拉取最新镜像", Response{})
	}

	if !dm.HasUIPassword() {
		return c.JSON(http.StatusForbidden, Response{
			"result": false,
			"code":   "UI_PASSWORD_REQUIRED",
			"err":    "请先设置 WebUI 访问密码后再使用固件升级功能",
		})
	}

	form, err := c.MultipartForm()
	if err != nil {
		return Error(&c, err.Error(), Response{})
	}
	files := form.File["files"]
	if len(files) == 0 {
		return Error(&c, "参数错误", Response{})
	}

	myDice.Logger.Info("收到新版本骰子上传请求")

	file := files[0]
	src, err := file.Open()
	if err != nil {
		return Error(&c, err.Error(), Response{})
	}
	defer func(src multipart.File) {
		_ = src.Close()
	}(src)

	// 先完整落盘到临时文件，再获取升级门闩，避免慢速上传长期占用全局门闩。
	tmpFile, err := os.CreateTemp(".", ".new_package.upload-*")
	if err != nil {
		return Error(&c, err.Error(), Response{})
	}
	tmpPath := tmpFile.Name()
	keepTmp := false
	defer func() {
		_ = tmpFile.Close()
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err = io.Copy(tmpFile, src); err != nil {
		return Error(&c, err.Error(), Response{})
	}
	if err = tmpFile.Close(); err != nil {
		return Error(&c, err.Error(), Response{})
	}
	if err = os.Chmod(tmpPath, 0o644); err != nil {
		return Error(&c, err.Error(), Response{})
	}

	if !dm.TryBeginUpgrade() {
		return c.JSON(http.StatusConflict, Response{
			"result": false,
			"code":   "UPGRADE_IN_PROGRESS",
			"err":    "已有固件升级正在进行中，请稍后再试",
		})
	}
	upgradingStarted := false
	defer func() {
		if !upgradingStarted {
			dm.EndUpgrade()
		}
	}()

	// TODO: 临时将逻辑写在这里，后续根据情况再调整
	fn := "./new_package"
	if runtime.GOOS == "windows" {
		fn += ".zip"
	} else {
		fn += ".tar.gz"
	}

	if err = os.Rename(tmpPath, fn); err != nil {
		return Error(&c, err.Error(), Response{})
	}
	keepTmp = true

	myDice.Logger.Info("新版本骰子上传成功")

	_ = Success(&c, Response{"result": true})

	upgradingStarted = true
	if !dm.UpdateSealdiceByFile(fn) {
		dm.EndUpgrade()
		myDice.Logger.Error("更新骰子失败")
	}

	return nil
}
