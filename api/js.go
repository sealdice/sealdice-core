package api

import (
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/dop251/goja"
	"github.com/labstack/echo/v4"

	"sealdice-core/dice"
)

func jsExec(c echo.Context) error {
	if !doAuth(c) {
		return c.JSON(http.StatusForbidden, nil)
	}
	if dm.JustForTest {
		return c.JSON(200, map[string]interface{}{
			"testMode": true,
		})
	}
	if !myDice.IsJsEnabled() {
		resp := c.JSON(200, map[string]interface{}{
			"result": false,
			"err":    "js扩展支持已关闭",
		})
		return resp
	}
	if myDice.IsJsReloading() {
		return c.JSON(200, map[string]interface{}{
			"result": false,
			"err":    "JS 扩展正在重载中，请稍后再试",
		})
	}
	printer := myDice.GetJsPrinter()
	if myDice.ExtLoopManager == nil || printer == nil {
		return c.JSON(200, map[string]interface{}{
			"result": false,
			"err":    "JS运行时未就绪",
		})
	}

	v := struct {
		Value string `json:"value"`
	}{}
	err := c.Bind(&v)
	if err != nil {
		return c.String(430, err.Error())
	}

	source := "(function(exports, require, module) {" + v.Value + "\n})()"
	loop := myDice.ExtLoopManager.GetWebLoop()
	if loop == nil {
		return c.JSON(200, map[string]interface{}{
			"result": false,
			"err":    "JS运行时未就绪",
		})
	}
	waitRun := make(chan int, 1)

	var ret goja.Value
	printer.RecordStart()
	scheduled := loop.RunOnLoop(func(vm *goja.Runtime) {
		defer func() {
			// 防止崩掉进程
			if r := recover(); r != nil {
				// fmt.Println("xx", r.(goja.Exception))
				printer.Error(fmt.Sprintf("JS脚本报错: %v", r))
			}
			waitRun <- 1
		}()
		ret, err = vm.RunString(source)
	})
	if !scheduled {
		_ = printer.RecordEnd()
		return c.JSON(200, map[string]interface{}{
			"result": false,
			"err":    "JS运行时未就绪",
		})
	}
	<-waitRun
	outputs := printer.RecordEnd()

	var retFinal interface{}
	if ret != nil {
		retFinal = ret.Export()
	}

	var errText interface{}
	if err != nil {
		errText = err.Error()
	}

	resp := c.JSON(200, map[string]interface{}{
		"result":  true,
		"ret":     retFinal,
		"outputs": outputs,
		"err":     errText,
	})

	return resp
}

func jsGetRecord(c echo.Context) error {
	if !doAuth(c) {
		return c.JSON(http.StatusForbidden, nil)
	}
	printer := myDice.GetJsPrinter()
	if !myDice.IsJsEnabled() || printer == nil {
		resp := c.JSON(200, map[string]interface{}{
			"outputs": []string{},
		})
		return resp
	}

	outputs := printer.RecordEnd()
	resp := c.JSON(200, map[string]interface{}{
		"outputs": outputs,
	})
	return resp
}

func jsDelete(c echo.Context) error {
	if !doAuth(c) {
		return c.JSON(http.StatusForbidden, nil)
	}
	if dm.JustForTest {
		return c.JSON(200, map[string]interface{}{
			"testMode": true,
		})
	}
	if !myDice.IsJsEnabled() {
		resp := c.JSON(200, map[string]interface{}{
			"result": false,
			"err":    "js扩展支持已关闭",
		})
		return resp
	}

	v := struct {
		Filename string `json:"filename"`
	}{}
	err := c.Bind(&v)

	if err == nil && v.Filename != "" {
		if js := myDice.JsFindScriptByFilename(v.Filename); js != nil {
			if delErr := dice.JsDeleteWithCheck(myDice, js); delErr != nil {
				if errors.Is(delErr, dice.ErrJsReloadInProgress) {
					return c.NoContent(http.StatusBadRequest)
				}
				return c.NoContent(http.StatusInternalServerError)
			}
		}
	}

	return c.JSON(http.StatusOK, nil)
}

func jsReload(c echo.Context) error {
	if !doAuth(c) {
		return c.JSON(http.StatusForbidden, nil)
	}
	if dm.JustForTest {
		return c.JSON(200, map[string]interface{}{
			"testMode": true,
		})
	}
	res, err := myDice.JsReloadWithOptions(dice.JsReloadOptions{
		Trigger:     "legacy-web",
		NonBlocking: true,
	})
	if err != nil {
		if errors.Is(err, dice.ErrJsReloadInProgress) {
			return c.NoContent(400)
		}
		return c.NoContent(500)
	}
	if res.Interrupted {
		return c.JSON(http.StatusOK, map[string]interface{}{
			"result":      false,
			"interrupted": true,
			"message":     res.Message,
		})
	}
	return c.NoContent(200)
}

func jsUpload(c echo.Context) error {
	if !doAuth(c) {
		return c.JSON(http.StatusForbidden, nil)
	}
	if dm.JustForTest {
		return c.JSON(200, map[string]interface{}{
			"testMode": true,
		})
	}

	// -----------
	// Read file
	// -----------

	// Source
	file, err := c.FormFile("file")
	if err != nil {
		return err
	}
	src, err := file.Open()
	if err != nil {
		return err
	}
	defer func(src multipart.File) {
		_ = src.Close()
	}(src)

	// Destination
	// fmt.Println("????", filepath.Join("./data/decks", file.Filename))
	file.Filename = strings.ReplaceAll(file.Filename, "/", "_")
	file.Filename = strings.ReplaceAll(file.Filename, "\\", "_")
	dst, err := os.Create(filepath.Join(myDice.BaseConfig.DataDir, "scripts", file.Filename)) // #nosec G703 -- path separators are replaced before joining.
	if err != nil {
		return err
	}
	defer func(dst *os.File) {
		_ = dst.Close()
	}(dst)

	// Copy
	if _, err = io.Copy(dst, src); err != nil {
		return err
	}

	return c.JSON(http.StatusOK, nil)
}

func jsList(c echo.Context) error {
	if !doAuth(c) {
		return c.JSON(http.StatusForbidden, nil)
	}
	if !myDice.IsJsEnabled() {
		resp := c.JSON(200, []*dice.JsScriptInfo{})
		return resp
	}

	type script struct {
		dice.JsScriptInfo
		BuiltinUpdated bool `json:"builtinUpdated"`
	}
	scriptSnap, digests := myDice.JsScriptListSnapshot()
	scripts := make([]*script, 0, len(scriptSnap))
	for i := range scriptSnap {
		info := scriptSnap[i]
		temp := script{
			JsScriptInfo:   info,
			BuiltinUpdated: info.Builtin && !digests[info.Digest],
		}
		scripts = append(scripts, &temp)
	}

	return c.JSON(http.StatusOK, scripts)
}

func jsShutdown(c echo.Context) error {
	if !doAuth(c) {
		return c.JSON(http.StatusForbidden, nil)
	}
	if dm.JustForTest {
		return c.JSON(http.StatusOK, map[string]interface{}{
			"testMode": true,
		})
	}

	if myDice.IsJsEnabled() {
		if err := myDice.JsShutdownWithCheck(); err != nil {
			if errors.Is(err, dice.ErrJsReloadInProgress) {
				return c.NoContent(http.StatusBadRequest)
			}
			return c.NoContent(http.StatusInternalServerError)
		}
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"result": true,
	})
}

func jsStatus(c echo.Context) error {
	return c.JSON(http.StatusOK, map[string]interface{}{
		"result": true,
		"status": myDice.IsJsEnabled(),
	})
}

func jsEnable(c echo.Context) error {
	if !doAuth(c) {
		return c.JSON(http.StatusForbidden, nil)
	}
	if dm.JustForTest {
		return c.JSON(200, map[string]interface{}{
			"testMode": true,
		})
	}
	v := struct {
		Name string `form:"name" json:"name"`
	}{}
	err := c.Bind(&v)

	if err == nil {
		dice.JsEnable(myDice, v.Name)
		return c.JSON(http.StatusOK, map[string]interface{}{
			"result": true,
			"name":   v.Name,
		})
	}
	return c.JSON(http.StatusBadRequest, nil)
}

func jsDisable(c echo.Context) error {
	if !doAuth(c) {
		return c.JSON(http.StatusForbidden, nil)
	}
	if dm.JustForTest {
		return c.JSON(200, map[string]interface{}{
			"testMode": true,
		})
	}
	v := struct {
		Name string `form:"name" json:"name"`
	}{}
	err := c.Bind(&v)

	if err == nil {
		dice.JsDisable(myDice, v.Name)
		return c.JSON(http.StatusOK, map[string]interface{}{
			"result": true,
			"name":   v.Name,
		})
	}

	return c.JSON(http.StatusBadRequest, nil)
}

func jsCheckUpdate(c echo.Context) error {
	if !doAuth(c) {
		return c.JSON(http.StatusForbidden, nil)
	}
	if dm.JustForTest {
		return Error(&c, "展示模式不支持该操作", Response{"testMode": true})
	}
	v := struct {
		Filename string `json:"filename"`
	}{}
	err := c.Bind(&v)

	if err == nil && v.Filename != "" {
		jsScript := myDice.JsFindScriptByFilename(v.Filename)
		if jsScript == nil {
			return Error(&c, "未找到脚本", Response{})
		}
		oldJs, newJs, tempFileName, errUpdate := myDice.JsCheckUpdate(jsScript)
		if errUpdate != nil {
			return Error(&c, errUpdate.Error(), Response{})
		}
		return Success(&c, Response{
			"old":          oldJs,
			"new":          newJs,
			"format":       "javascript",
			"filename":     jsScript.Filename,
			"tempFileName": tempFileName,
		})
	}
	return Success(&c, Response{})
}

func jsUpdate(c echo.Context) error {
	if !doAuth(c) {
		return c.JSON(http.StatusForbidden, nil)
	}
	if dm.JustForTest {
		return Error(&c, "展示模式不支持该操作", Response{"testMode": true})
	}
	if !myDice.IsJsEnabled() {
		return Error(&c, "js扩展支持已关闭", Response{})
	}

	v := struct {
		Filename     string `json:"filename"`
		TempFileName string `json:"tempFileName"`
	}{}
	err := c.Bind(&v)

	if err == nil && v.Filename != "" {
		if jsScript := myDice.JsFindScriptByFilename(v.Filename); jsScript != nil {
			err = myDice.JsUpdate(jsScript, v.TempFileName)
			if err != nil {
				return Error(&c, err.Error(), Response{})
			}
			myDice.MarkModified()
		}
	}
	return Success(&c, Response{})
}
