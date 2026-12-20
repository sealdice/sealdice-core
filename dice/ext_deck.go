// 抽牌模块
// Dice牌堆参考资料 https://forum.kokona.tech/d/167-json-pai-dui-bian-xie-cong-ru-men-dao-jin-jie

package dice

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mitchellh/mapstructure"
	"github.com/pelletier/go-toml/v2"
	"github.com/sahilm/fuzzy"
	ds "github.com/sealdice/dicescript"
	"github.com/tailscale/hujson"
	"gopkg.in/yaml.v3"

	"sealdice-core/utils/weighted"
)

type DeckDiceEFormat struct {
	Title      []string `json:"_title"`
	Author     []string `json:"_author"`
	Date       []string `json:"_date"`
	UpdateDate []string `json:"_updateDate"`
	Brief      []string `json:"_brief"`
	Version    []string `json:"_version"`
	License    []string `json:"_license"`
	// Export  []string `json:"_export"` // 导出项，类似command
	// Keys  []string `json:"_keys"` // 导出项，类似command
	// 一组牌        []string `json:"一组牌"`

	// 更新支持字段
	StoreID    []string `json:"_storeID"`
	UpdateUrls []string `json:"_updateUrls"`
	Etag       []string `json:"_etag"`
}

type DeckSinaNyaFormat struct {
	Name    string   `json:"name"    yaml:"name"`
	Author  string   `json:"author"  yaml:"author"`
	Version int      `json:"version" yaml:"version"`
	Command string   `json:"command" yaml:"command"`
	License string   `json:"license" yaml:"license"`
	Desc    string   `json:"desc"    yaml:"desc"`
	Info    []string `json:"info"    yaml:"info"`
	Default []string `json:"default" yaml:"default"`
	// 一组牌        []string `json:"一组牌"`

	// 更新支持字段
	StoreID    string   `json:"store_id"    yaml:"store_id"`
	UpdateUrls []string `json:"update_urls" yaml:"update_urls"`
	Etag       string   `json:"etag"        yaml:"etag"`
}

type SealMeta struct {
	Title         string    `toml:"title"`
	Author        string    `toml:"author"`
	Authors       []string  `toml:"authors"`
	Version       string    `toml:"version"`
	License       string    `toml:"license"`
	Date          time.Time `toml:"date"`
	UpdateDate    time.Time `toml:"update_date"`
	Desc          string    `toml:"desc"`
	FormatVersion int64     `toml:"format_version"`

	StoreID    string   `toml:"store_id"`
	UpdateUrls []string `toml:"update_urls"`
	Etag       string   `toml:"etag"`
}

type SealComplexSingleDeck struct {
	Export  bool     `mapstructure:"export"  toml:"export"`
	Visible bool     `mapstructure:"visible" toml:"visible"`
	Aliases []string `mapstructure:"aliases" toml:"aliases"`
	Replace bool     `mapstructure:"replace" toml:"replace"` // 是否放回

	// 文本牌组项
	Options []string `mapstructure:"options" toml:"options"`

	// 云牌组项
	CloudExtra  bool     `mapstructure:"cloud_extra"  toml:"cloud_extra"`
	Distinct    bool     `mapstructure:"distinct"     toml:"distinct"`
	OptionsUrls []string `mapstructure:"options_urls" toml:"options_urls"`
}

type DeckSealFormat struct {
	Meta  SealMeta            `toml:"meta"`
	Decks map[string][]string `toml:"decks"`
}

type CloudDeckItemInfo struct {
	Distinct    bool
	OptionsUrls []string
}

type DeckInfo struct {
	storage            *deckBlockStore
	contentVersion     uint64
	cacheSourceSHA     string
	cacheSourceBytes   int64
	cacheHit           bool
	sourceStoreID      string
	sourceEtag         string
	Enable             bool                          `json:"enable"        yaml:"enable"`
	ErrText            string                        `json:"errText"       yaml:"errText"`
	Filename           string                        `json:"filename"      yaml:"filename"`
	Format             string                        `json:"format"        yaml:"format"`        // 几种：“SinaNya” ”Dice!“ "Seal"
	FormatVersion      int64                         `json:"formatVersion" yaml:"formatVersion"` // 格式版本，默认都是1
	FileFormat         string                        `json:"fileFormat"    yaml:"-"`             // json / yaml / toml / jsonc
	Name               string                        `json:"name"          yaml:"name"`
	Version            string                        `json:"version"       yaml:"-"`
	Author             string                        `json:"author"        yaml:"-"`
	License            string                        `json:"license"       yaml:"-"` // 许可协议，如cc-by-nc等
	Command            map[string]bool               `json:"command"       yaml:"-"` // 牌堆命令名
	DeckItems          map[string][]string           `json:"-"             yaml:"-"`
	Date               string                        `json:"date"          yaml:"-"`
	UpdateDate         string                        `json:"updateDate"    yaml:"-"`
	Desc               string                        `json:"desc"          yaml:"-"`
	Info               []string                      `json:"-"             yaml:"-"`
	RawData            *map[string][]string          `json:"-"             yaml:"-"`
	UpdateUrls         []string                      `json:"updateUrls"    yaml:"updateUrls"`
	Etag               string                        `json:"etag"          yaml:"etag"`
	Cloud              bool                          `json:"cloud"         yaml:"cloud"` // 含有云端内容
	CloudDeckItemInfos map[string]*CloudDeckItemInfo `json:"-"             yaml:"-"`
	StoreID            string                        `json:"storeID"       yaml:"storeID"`
	/** 所属扩展包ID，空表示独立安装 */
	PackageID string `json:"packageId"     yaml:"-"`
}

func tryParseDiceE(content []byte, deckInfo *DeckInfo, jsoncDirectly bool) error {
	// 移除注释
	standardJson, isRFC, err := standardizeJson(content)
	if err != nil {
		return err
	}

	jsonData := map[string][]string{}
	rawJsonData := map[string]any{}
	err = json.Unmarshal(standardJson, &rawJsonData)
	if err != nil {
		return err
	}
	for k, value := range rawJsonData {
		if k == "$schema" {
			continue
		} else if k == "helpdoc" {
			if _, ok := value.(map[string]any); ok {
				return errors.New("该文件疑似为帮助文档，而不是牌堆文件")
			}
		}
		if val, ok := value.([]any); ok {
			v := make([]string, 0, len(val))
			for _, elem := range val {
				if vv, ok := elem.(string); ok {
					v = append(v, vv)
				}
			}
			jsonData[k] = v
		}
	}

	jsonData2 := DeckDiceEFormat{}
	err = json.Unmarshal(standardJson, &jsonData2)
	if err != nil {
		return err
	}

	// 存在 _export
	exports, exportsExists := jsonData["_export"]
	if !exportsExists {
		exports, exportsExists = jsonData["_exports"]
	}
	if exportsExists {
		for _, i := range exports {
			deckInfo.Command[i] = true
		}
	}

	// 存在 _keys，仅显示keys但都能抽
	keysInfo, keysExists := jsonData["_keys"]
	if keysExists { //nolint:nestif
		for _, i := range keysInfo {
			deckInfo.Command[i] = true
		}

		for k, v := range jsonData {
			deckInfo.DeckItems[k] = v

			// 不存在 _export
			if !exportsExists {
				if !strings.HasPrefix(k, "_") {
					_, exists := deckInfo.Command[k]
					if !exists {
						deckInfo.Command[k] = false
					}
				}
			}
		}
	} else {
		// 不存在 _keys 默认为全部显示
		for k, v := range jsonData {
			deckInfo.DeckItems[k] = v

			// 不存在 _export
			if !exportsExists {
				if !strings.HasPrefix(k, "_") {
					deckInfo.Command[k] = true
				}
			}
		}
	}

	deckInfo.Name = strings.Join(jsonData2.Title, " / ")
	deckInfo.Author = strings.Join(jsonData2.Author, " / ")
	deckInfo.Version = strings.Join(jsonData2.Version, " / ")
	deckInfo.License = strings.Join(jsonData2.License, " / ")
	deckInfo.Date = strings.Join(jsonData2.Date, " / ")
	deckInfo.UpdateDate = strings.Join(jsonData2.UpdateDate, " / ")
	deckInfo.Desc = strings.Join(jsonData2.Brief, "\n")
	deckInfo.Format = "Dice!"
	deckInfo.FormatVersion = 1
	if !jsoncDirectly && isRFC {
		deckInfo.FileFormat = "json"
	} else {
		deckInfo.FileFormat = "jsonc"
	}
	deckInfo.Enable = true
	if len(jsonData2.StoreID) > 0 {
		deckInfo.StoreID = jsonData2.StoreID[0]
		deckInfo.sourceStoreID = jsonData2.StoreID[0]
	}
	deckInfo.UpdateUrls = jsonData2.UpdateUrls
	if len(jsonData2.Etag) > 0 {
		deckInfo.Etag = jsonData2.Etag[0]
		deckInfo.sourceEtag = jsonData2.Etag[0]
	}
	deckInfo.RawData = &jsonData
	return nil
}

func standardizeJson(src []byte) (converted []byte, isRFC bool, err error) {
	jsonValue, err := hujson.Parse(src)
	if err != nil {
		return nil, false, err
	}
	isRFC = jsonValue.IsStandard()
	if !isRFC {
		jsonValue.Standardize()
	}
	return jsonValue.Pack(), isRFC, nil
}

func tryParseSinaNya(content []byte, deckInfo *DeckInfo) error {
	yamlData := map[string]interface{}{}
	err := yaml.Unmarshal(content, &yamlData)
	if err != nil {
		return err
	}
	yamlData2 := DeckSinaNyaFormat{}
	err = yaml.Unmarshal(content, &yamlData2)
	if err != nil {
		return err
	}

	yamlDataFix := map[string][]string{}
	for k, v := range yamlData {
		vs1, ok := v.([]interface{})
		if ok {
			vs2 := make([]string, len(vs1))
			for i, v := range vs1 {
				vs2[i], _ = v.(string)
			}

			yamlDataFix[k] = vs2
		}
	}

	if yamlData2.Default != nil {
		deckInfo.Command[yamlData2.Command] = true
		deckInfo.DeckItems[yamlData2.Command] = yamlData2.Default
		for k, v := range yamlDataFix {
			deckInfo.DeckItems[k] = v
		}
	} else {
		for k, v := range yamlDataFix {
			deckInfo.DeckItems[k] = v
			deckInfo.Command[k] = true
		}
	}

	deckInfo.Name = yamlData2.Name
	deckInfo.Author = yamlData2.Author
	deckInfo.Version = strconv.Itoa(yamlData2.Version)
	deckInfo.License = yamlData2.License
	deckInfo.Desc = yamlData2.Desc
	deckInfo.Info = yamlData2.Info
	deckInfo.RawData = &yamlDataFix
	deckInfo.Format = "SinaNya"
	deckInfo.FormatVersion = 1
	deckInfo.FileFormat = "yaml"
	deckInfo.Enable = true
	deckInfo.StoreID = yamlData2.StoreID
	deckInfo.UpdateUrls = yamlData2.UpdateUrls
	deckInfo.Etag = yamlData2.Etag
	return nil
}

func tryParseSeal(content []byte, deckInfo *DeckInfo) error {
	tomlData := map[string]interface{}{}
	err := toml.Unmarshal(content, &tomlData)
	if err != nil {
		return err
	}
	deckData := DeckSealFormat{}
	err = toml.Unmarshal(content, &deckData)
	if err != nil {
		return err
	}

	tomlDataFix := map[string][]string{}

	// 简单牌组
	for name, deckItems := range deckData.Decks {
		deckInfo.DeckItems[name] = deckItems
		tomlDataFix[name] = deckItems
		if strings.HasPrefix(name, "__") {
			continue
		} else if strings.HasPrefix(name, "_") {
			deckInfo.Command[name] = false
		} else {
			deckInfo.Command[name] = true
		}
	}

	// 复杂牌组
	for k, v := range tomlData {
		if k == "" || k == "meta" || k == "decks" {
			continue
		}

		item := SealComplexSingleDeck{}
		itemData, ok := v.(map[string]interface{})
		if !ok {
			continue
		}
		err := mapstructure.Decode(itemData, &item)
		if err == nil {
			deckItemName := k
			deckInfo.DeckItems[deckItemName] = item.Options
			tomlDataFix[deckItemName] = item.Options
			if !item.Export {
				continue
			} else if !item.Visible {
				deckInfo.Command[deckItemName] = false
			} else {
				deckInfo.Command[deckItemName] = true
			}

			// 别名
			fakeData := []string{"{" + deckItemName + "}"}
			for _, alias := range item.Aliases {
				deckInfo.DeckItems[alias] = fakeData
				tomlDataFix[alias] = fakeData
				if !item.Export {
					continue
				} else if !item.Visible {
					deckInfo.Command[alias] = false
				} else {
					deckInfo.Command[alias] = true
				}
			}

			// 云牌组项
			if item.CloudExtra {
				deckInfo.Cloud = true
				deckInfo.CloudDeckItemInfos[deckItemName] = &CloudDeckItemInfo{
					Distinct:    item.Distinct,
					OptionsUrls: item.OptionsUrls,
				}
			}
		}
	}

	meta := deckData.Meta
	deckInfo.Name = meta.Title
	var author string
	if meta.Authors != nil {
		author = strings.Join(meta.Authors, " / ")
	} else {
		author = meta.Author
	}
	if meta.FormatVersion == 0 {
		meta.FormatVersion = 1
	}

	deckInfo.Author = author
	deckInfo.Version = meta.Version
	deckInfo.License = meta.License
	deckInfo.Date = meta.Date.Format("2006-01-02")
	deckInfo.UpdateDate = meta.UpdateDate.Format("2006-01-02")
	deckInfo.Desc = meta.Desc
	deckInfo.Format = "Seal"
	deckInfo.FormatVersion = meta.FormatVersion
	deckInfo.FileFormat = "toml"
	deckInfo.Enable = true
	deckInfo.StoreID = meta.StoreID
	deckInfo.UpdateUrls = meta.UpdateUrls
	deckInfo.Etag = meta.Etag
	deckInfo.RawData = &tomlDataFix
	return nil
}

func isPrefixWithUtf8Bom(buf []byte) bool {
	return len(buf) >= 3 && buf[0] == 0xEF && buf[1] == 0xBB && buf[2] == 0xBF
}

func DeckTryParse(d *Dice, fn string) {
	DeckTryParseWithPackage(d, fn, "")
}

func parseDeck(d *Dice, fn string, content []byte, deckInfo *DeckInfo) bool {
	if isPrefixWithUtf8Bom(content) {
		content = content[3:]
	}
	ext := strings.ToLower(path.Ext(fn))
	var err error

	switch ext {
	case ".json":
		err = tryParseDiceE(content, deckInfo, false)
	case ".jsonc":
		err = tryParseDiceE(content, deckInfo, true)
	case ".yaml", ".yml":
		err = tryParseSinaNya(content, deckInfo)
	case ".toml":
		err = tryParseSeal(content, deckInfo)
	default:
		d.Logger.Infof("牌堆文件“%s”是未知格式，尝试以json和yaml格式解析", fn)
		if tryParseDiceE(content, deckInfo, false) != nil {
			err = tryParseSinaNya(content, deckInfo)
		}
	}

	if err != nil {
		d.Logger.Errorf("牌堆文件“%s”解析失败 %v", fn, err)
		deckInfo.Enable = false
		deckInfo.ErrText = err.Error()
		return false
	}
	return true
}

// DecksDetect 检查牌堆
func DecksDetect(d *Dice) {
	DeckReload(d)
}

func detectDecks(d *Dice) []*DeckInfo {
	var decks []*DeckInfo
	// 先进行zip解压
	_ = filepath.Walk("data/decks", func(path string, info fs.FileInfo, err error) error {
		if err != nil {
			return nil //nolint:nilerr // Unreadable paths must not prevent loading other decks.
		}
		if info.IsDir() && strings.EqualFold(info.Name(), "assets") {
			return fs.SkipDir
		}
		if info.IsDir() && strings.EqualFold(info.Name(), "images") {
			return fs.SkipDir
		}

		if !info.IsDir() {
			if strings.HasSuffix(info.Name(), ".deck") {
				dest := filepath.Join(filepath.Dir(path), "_"+info.Name())
				if _, err := os.Stat(dest); err != nil {
					d.Logger.Info("检测到可能是新的压缩牌堆文件，准备自动解压:", info.Name())
					if isDeckFile(path) {
						_ = unzipSource(path, dest)
					} else {
						d.Logger.Info("目标并非压缩牌堆文件:", info.Name())
					}
				}
			}
		}

		return nil
	})

	_ = filepath.Walk("data/decks", func(path string, info fs.FileInfo, err error) error {
		if err != nil {
			return nil //nolint:nilerr // Unreadable paths must not prevent loading other decks.
		}
		if info.IsDir() && strings.EqualFold(info.Name(), "assets") {
			return fs.SkipDir
		}
		if info.IsDir() && strings.EqualFold(info.Name(), "images") {
			return fs.SkipDir
		}
		if !info.IsDir() && strings.HasPrefix(info.Name(), ".deck") {
			return nil
		}
		if info.Name() == "info.yaml" {
			return nil
		}

		if !info.IsDir() {
			ext := filepath.Ext(path)
			if ext == ".json" || ext == ".jsonc" || ext == ".yml" || ext == ".yaml" || ext == ".toml" || ext == "" {
				if deck := d.readDeck(path, ""); deck != nil {
					decks = append(decks, deck)
				}
			}
		}
		return nil
	})

	// 加载扩展包内的牌堆
	if d.PackageManager != nil {
		for _, deckFile := range d.PackageManager.GetEnabledContentFiles("decks") {
			ext := filepath.Ext(deckFile.Path)
			if ext == ".json" || ext == ".jsonc" || ext == ".yml" || ext == ".yaml" || ext == ".toml" {
				d.Logger.Infof("正在加载扩展包 %s 的牌堆: %s", deckFile.PackageID, deckFile.Path)
				if deck := d.readDeck(deckFile.Path, deckFile.PackageID); deck != nil {
					decks = append(decks, deck)
				}
			}
		}
	}
	return decks
}

// DeckTryParseWithPackage 解析牌堆并设置所属扩展包ID
func DeckTryParseWithPackage(d *Dice, fn string, packageID string) {
	d.deckLoadMu.Lock()
	defer d.deckLoadMu.Unlock()
	deck := d.readDeck(fn, packageID)
	if deck == nil {
		return
	}
	decks := d.activeDecksSnapshot()
	retainDecks(decks)
	d.publishDecks(append(decks, deck))
}

func DeckDelete(d *Dice, deck *DeckInfo) {
	dirPath := filepath.Dir(deck.Filename)
	dirName := filepath.Base(dirPath)

	var topPath, topName string
	for filepath.ToSlash(dirPath) != "data/decks" && dirPath != "." {
		if strings.HasPrefix(dirName, "_") && strings.HasSuffix(dirName, ".deck") {
			topPath = dirPath
			topName = dirName
		}
		dirPath = filepath.Dir(dirPath)
		dirName = filepath.Base(dirPath)
	}
	if topPath != "" {
		_ = os.RemoveAll(topPath)
		zipFilename := filepath.Join(filepath.Dir(topPath), topName[1:])
		os.Remove(zipFilename)
	} else {
		_ = os.Remove(deck.Filename)
	}
	DeckReload(d)
}

type DeckCommandListItem struct {
	command string
	deck    *DeckInfo
	visible bool // 是否可见: 指定了_key列表的牌堆, 没有在_key中的visible=false
}

type DeckCommandListItems []*DeckCommandListItem

func (e DeckCommandListItems) String(i int) string {
	// 如果可见, 返回牌组名; 否则, 返回空字符串以避免模糊匹配命中
	if e[i].visible {
		return e[i].command
	}
	return ""
}

func (e DeckCommandListItems) Len() int {
	return len(e)
}

func DeckReload(d *Dice) {
	d.deckLoadMu.Lock()
	defer d.deckLoadMu.Unlock()
	d.Logger.Infof("从此目录加载牌堆: %s", "data/decks")
	decks := detectDecks(d)
	previous := map[string]*DeckInfo{}
	for _, deck := range d.activeDecksSnapshot() {
		previous[deck.Filename] = deck
	}
	for i, deck := range decks {
		if old := previous[deck.Filename]; deck.ErrText != "" && old != nil && old.Enable {
			if old.storage != nil {
				old.storage.retain()
			}
			decks[i] = old
			d.Logger.Warnf("牌堆 %s 重载失败，保留上一有效版本: %s", deck.Filename, deck.ErrText)
		}
	}
	d.publishDecks(decks)
	d.pruneDeckDiskCache(decks)
	d.Logger.Infof("加载完成，现有牌堆 %d 个", len(decks))
}

func deckDraw(ctx *MsgContext, deckName string, shufflePool bool) (bool, string, error) {
	parent := ctx.deckSnapshot
	scope := ctx.Dice.acquireDeckScope(parent)
	ctx.deckSnapshot = scope
	defer func() {
		ctx.deckSnapshot = parent
		ctx.Dice.releaseDeckScope(scope)
	}()
	if ctx.deckPoolCatalog != scope.catalog.version {
		ctx.DeckPools = nil
		ctx.deckIndexPools = nil
		ctx.deckPoolCatalog = scope.catalog.version
	}
	for _, i := range scope.catalog.decks {
		if i.Enable {
			_, deckExists := i.Command[deckName]
			if deckExists {
				a, b := executeDeck(ctx, i, deckName, shufflePool)
				return true, a, b
			}
		}
	}
	return false, "", nil
}

func deckCommandAvailable(commands DeckCommandListItems, deckName string) bool {
	for _, item := range commands {
		if item != nil && item.deck != nil && item.deck.Enable {
			if _, ok := item.deck.Command[deckName]; ok {
				return true
			}
		}
	}
	return false
}

func RegisterBuiltinExtDeck(d *Dice) {
	helpDraw := "" +
		".draw help // 显示本帮助\n" +
		".draw keys // 查看可抽取的牌组列表\n" +
		".draw keys <牌堆> // 查看特定牌堆可抽取的牌组列表\n" +
		".draw search <牌组名称> // 搜索相关牌组\n" +
		".draw reload // 从硬盘重新装载牌堆，仅Master可用\n" +
		".draw list // 查看载入的牌堆文件\n" +
		".draw <牌组名称> // 进行抽牌"

	cmdDraw := &CmdItemInfo{
		EnableExecuteTimesParse: true,
		Name:                    "draw",
		ShortHelp:               helpDraw,
		Help:                    "抽牌命令: \n" + helpDraw,
		Solve: func(ctx *MsgContext, msg *Message, cmdArgs *CmdArgs) CmdExecuteResult {
			commands := d.deckCommandsSnapshot()

			cmdArgs.ChopPrefixToArgsWith("list", "help", "reload", "search", "keys", "desc")
			deckName := cmdArgs.GetArgN(1)

			if deckName == "" {
				return CmdExecuteResult{Matched: true, Solved: true, ShowHelp: true}
			}

			if strings.EqualFold(deckName, "list") { //nolint:nestif
				var textBuilder strings.Builder
				for _, i := range ctx.Dice.DeckListSnapshot() {
					if i.Enable {
						author := fmt.Sprintf(" 作者:%s", i.Author)
						version := fmt.Sprintf(" 版本:%s", i.Version)
						count := 0
						for _, vis := range i.Command {
							if vis {
								count++
							}
						}
						fmt.Fprintf(&textBuilder, "- %s 格式: %s%s%s 牌组数量: %d\n", i.Name, i.Format, author, version, count)
					}
				}
				text := textBuilder.String()
				VarSetValueStr(ctx, "$t牌堆列表", text)
				ReplyToSender(ctx, msg, DiceFormatTmpl(ctx, "其它:抽牌_牌堆列表"))
			} else if strings.EqualFold(deckName, "desc") {
				// 查看详情
				text := cmdArgs.GetArgN(2)
				matches := fuzzy.FindFrom(text, commands)
				if len(matches) > 0 {
					text := "牌堆信息:\n"
					i := commands[matches[0].Index].deck
					author := fmt.Sprintf("作者: %s", i.Author)
					version := fmt.Sprintf("版本: %s", i.Version)
					var cmds []string
					for j, vis := range i.Command {
						if vis {
							cmds = append(cmds, j)
						}
					}
					text += fmt.Sprintf("牌堆: %s\n格式: %s\n%s\n%s\n牌组数量: %d\n", i.Name, i.Format, author, version, len(cmds))
					if i.Date != "" {
						time := fmt.Sprintf("时间: %s\n", i.Date)
						text += time
					}
					if i.UpdateDate != "" {
						time := fmt.Sprintf("更新时间: %s\n", i.UpdateDate)
						text += time
					}

					text += "牌组: " + strings.Join(cmds, "/")
					ReplyToSender(ctx, msg, text)
				} else {
					ReplyToSender(ctx, msg, "此关键字未找到牌堆")
				}
			} else if strings.EqualFold(deckName, "help") {
				return CmdExecuteResult{Matched: true, Solved: true, ShowHelp: true}
			} else if strings.EqualFold(deckName, "keys") {
				specified := cmdArgs.GetArgN(2)
				text := "牌组关键字列表:\n"
				var keys []string
				for _, i := range ctx.Dice.DeckListSnapshot() {
					if i.Enable {
						if strings.Contains(i.Name, specified) {
							for j, isShow := range i.Command {
								if isShow {
									keys = append(keys, j)
								}
							}
						}
					}
				}
				VarSetValueStr(ctx, "$t原始列表", strings.Join(keys, "/"))

				keysStr := DiceFormatTmpl(ctx, "其它:抽牌_列表")
				if keysStr == "" {
					text += DiceFormatTmpl(ctx, "其它:抽牌_列表_没有牌组")
				} else {
					text += keysStr
				}
				ReplyToSender(ctx, msg, text)
			} else if strings.EqualFold(deckName, "reload") {
				if ctx.PrivilegeLevel < 100 {
					ReplyToSender(ctx, msg, "你不具备Master权限")
				} else {
					if ctx.Dice.Parent.JustForTest {
						ReplyToSender(ctx, msg, "此指令在展示模式下不可用")
						return CmdExecuteResult{Matched: true, Solved: true}
					}

					DeckReload(d)
					ReplyToSender(ctx, msg, "牌堆已经重新装载")
				}
			} else if strings.EqualFold(deckName, "search") {
				text := cmdArgs.GetArgN(2)
				if text != "" {
					matches := fuzzy.FindFrom(text, commands)

					right := len(matches)
					if right == 0 {
						ReplyToSender(ctx, msg, DiceFormatTmpl(ctx, "其它:抽牌_找不到牌组"))
					} else {
						if right > 10 {
							right = 3
						}
						var reply strings.Builder
						reply.WriteString("找到以下牌组:\n")
						for _, i := range matches[:right] {
							reply.WriteString("- ")
							reply.WriteString(i.Str)
							reply.WriteString("\n")
						}
						ReplyToSender(ctx, msg, reply.String())
					}
				} else {
					ReplyToSender(ctx, msg, "请给出要搜索的关键字")
				}
			} else {
				VarSetValueStr(ctx, "$t牌组", deckName)
				replyNotFound := func() {
					matches := fuzzy.FindFrom(deckName, commands)
					right := len(matches)
					if right > 10 {
						right = 4
					}
					if right > 0 {
						var textBuilder strings.Builder
						textBuilder.WriteString(DiceFormatTmpl(ctx, "其它:抽牌_找不到牌组_存在类似"))
						textBuilder.WriteString("\n")
						for _, i := range matches[:right] {
							textBuilder.WriteString("- ")
							textBuilder.WriteString(i.Str)
							textBuilder.WriteString("\n")
						}
						ReplyToSender(ctx, msg, textBuilder.String())
					} else {
						ReplyToSender(ctx, msg, DiceFormatTmpl(ctx, "其它:抽牌_找不到牌组"))
					}
				}
				if !deckCommandAvailable(commands, deckName) {
					replyNotFound()
					return CmdExecuteResult{Matched: true, Solved: true}
				}

				times := 1
				if t := cmdArgs.GetArgN(2); t != "" {
					times64, _ := strconv.ParseInt(t, 10, 64)
					times = int(times64)
				}
				if cmdArgs.SpecialExecuteTimes > times {
					times = cmdArgs.SpecialExecuteTimes
				}
				if times > 0 && int64(times) > ctx.Dice.GetMaxDeckDrawCount() {
					VarSetValueStr(ctx, "$t次数", strconv.Itoa(times))
					ReplyToSender(ctx, msg, DiceFormatTmpl(ctx, "其它:抽牌_轮数过多警告"))
					return CmdExecuteResult{Matched: true, Solved: true}
				}
				if times <= 0 {
					return CmdExecuteResult{Matched: true, Solved: true}
				}

				results := make([]string, 0, times)
				for range times {
					exists, result, err := deckDraw(ctx, deckName, true)
					if !exists {
						replyNotFound()
						return CmdExecuteResult{Matched: true, Solved: true}
					}
					if err != nil {
						result = fmt.Sprintf("<%s>", err.Error())
					}
					results = append(results, result)
				}

				sep := DiceFormatTmpl(ctx, "其它:抽牌_分隔符")
				prefix := DiceFormatTmpl(ctx, "其它:抽牌_结果前缀")
				ReplyToSender(ctx, msg, prefix+strings.Join(results, sep))
			}
			return CmdExecuteResult{Matched: true, Solved: true}
		},
	}

	theExt := &ExtInfo{
		Name:       "deck", // 扩展的名称，需要用于开启和关闭指令中，写简短点
		Version:    "1.0.0",
		Author:     "木落",
		Brief:      "牌堆扩展，提供.deck指令支持，兼容Dice!和塔系牌堆",
		Official:   true,
		AutoActive: true, // 是否自动开启
		OnCommandReceived: func(ctx *MsgContext, msg *Message, cmdArgs *CmdArgs) {
		},
		OnLoad: func() {
			DeckReload(d)
		},
		GetDescText: GetExtensionDesc,
		CmdMap: CmdMapCls{
			"draw": cmdDraw,
			"deck": cmdDraw,
		},
	}

	d.RegisterExtension(theExt)
}

func deckStringFormat(ctx *MsgContext, deckInfo *DeckInfo, s string) (string, error) {
	//  ***n***
	// 规则参考: https://sinanya.com/#/MakeFile
	// 1. 提取 {}
	re := regexp.MustCompile(`{[$%]?.+?}`)
	s = CompatibleReplace(ctx, s)
	m := re.FindAllStringIndex(s, -1)

	for _i := len(m) - 1; _i >= 0; _i-- {
		i := m[_i]

		var text string
		var err error

		deckName := s[i[0]:i[1]]

		// 特殊变量检查
		if deckName == "{player}" {
			if ctx.Player != nil {
				text = ctx.Player.Name
			} else {
				text = "%未知用户%"
			}
			s = s[:i[0]] + text + s[i[1]:]
			continue
		}
		if deckName == "{self}" {
			text = DiceFormatTmpl(ctx, "核心:骰子名字")
			s = s[:i[0]] + text + s[i[1]:]
			continue
		}

		sign := deckName[1]
		signLength := 0
		hasSign := sign == '$' || sign == '%'
		if hasSign {
			signLength++
		}

		deckName = deckName[1+signLength : len(deckName)-1]

		exists := deckInfo.DeckItems[deckName] != nil
		if deckInfo.storage != nil {
			group, found := deckInfo.storage.group(deckName)
			exists = found && !group.nilItems
		}
		if !exists {
			text = "<%未知牌组-" + deckName + "%>"
		} else {
			useShufflePool := sign != '%'
			if deckInfo.Format == "SinaNya" {
				useShufflePool = !useShufflePool
			}

			text, err = executeDeck(ctx, deckInfo, deckName, useShufflePool)
			if err != nil {
				if err.Error() == "超出遍历次数" {
					text = "<%抽取错误-可能死循环-" + deckName + "%>"
					// 触发错误，回滚文本。避免出现:
					//  draw keys能看到我 draw keys能看到我 draw keys能看到我 draw keys能看到我 <%抽取错误-超出遍历次数-导出牌组%>
					return text, err
				}
				text = "<%抽取错误-" + deckName + "%>"
			}
		}

		s = s[:i[0]] + text + s[i[1]:]
	}

	s = strings.ReplaceAll(s, "【name】", "{$t玩家}")
	s = strings.ReplaceAll(s, "[name]", "{$t玩家}")

	re = regexp.MustCompile(`\[.+?]`)
	m = re.FindAllStringIndex(s, -1)

	for _i := len(m) - 1; _i >= 0; _i-- {
		i := m[_i]

		text := s[i[0]:i[1]]
		if strings.HasPrefix(text, "[CQ:") {
			continue
		}

		if isResourceCode(text) {
			continue
		}

		runeText, rest := extractExecuteContent(s[i[0]:])
		text = "{" + runeText + "}"
		if runeText == "" {
			text = ""
		}
		s = s[:i[0]] + text + rest
		// fmt.Println("!!!!", text, "|", rest)
		// text = "{" + text[1:len(text)-1] + "}"
		// s = s[:i[0]] + text + s[i[1]:]
	}

	// 在进入消息解析前，按牌堆文件位置固定 ./ 资源路径。
	s = rewriteRelativeResourcePaths(deckInfo.Filename, s)

	s = strings.ReplaceAll(s, "\n", `\n`)
	if ctx.Dice.getTargetVmEngineVersion(VMVersionDeck) == "v1" {
		return DiceFormatV1(ctx, s)
	} else {
		return DiceFormatV2(ctx, s)
	}
}

func executeDeck(ctx *MsgContext, deckInfo *DeckInfo, deckName string, shufflePool bool) (string, error) {
	var key string
	ctx.deckDepth++
	if ctx.deckDepth > 20000 {
		return "", errors.New("超出遍历次数")
	}
	if deckInfo.storage != nil && deckInfo.CloudDeckItemInfos[deckName] == nil {
		text, err := drawStoredDeck(ctx, deckInfo, deckName, shufflePool)
		if err != nil {
			return "", err
		}
		return deckStringFormat(ctx, deckInfo, text)
	}

	if shufflePool {
		var pool *ShuffleRandomPool
		if ctx.DeckPools == nil {
			ctx.DeckPools = map[*DeckInfo]map[string]*ShuffleRandomPool{}
		}

		if ctx.DeckPools[deckInfo] == nil {
			ctx.DeckPools[deckInfo] = map[string]*ShuffleRandomPool{}
		}

		deckGroup, err := getDeckGroup(deckInfo, deckName)
		if err != nil {
			return "", err
		}
		if len(deckGroup) == 0 {
			return "", errors.New("牌组为空，请检查格式是否正确")
		}
		if ctx.DeckPools[deckInfo][deckName] == nil {
			ctx.DeckPools[deckInfo][deckName] = DeckToShuffleRandomPoolWithSource(ctx.getDiceSource(), deckGroup)
		}

		pool = ctx.DeckPools[deckInfo][deckName]
		if pool == nil || len(pool.data) == 0 || pool.max < 1 {
			ctx.DeckPools[deckInfo][deckName] = DeckToShuffleRandomPoolWithSource(ctx.getDiceSource(), deckGroup)
		}

		pool = ctx.DeckPools[deckInfo][deckName]
		if pool == nil {
			return "", errors.New("牌组无有效条目，请检查权重配置")
		}
		var pickErr error
		key, pickErr = pool.TryPickWithSource(ctx.getDiceSource())
		if errors.Is(pickErr, errShuffleRandomPoolExhausted) {
			ctx.DeckPools[deckInfo][deckName] = DeckToShuffleRandomPoolWithSource(ctx.getDiceSource(), deckGroup)
			pool = ctx.DeckPools[deckInfo][deckName]
			if pool == nil {
				return "", errors.New("牌组无有效条目，请检查权重配置")
			}
			key, pickErr = pool.TryPickWithSource(ctx.getDiceSource())
		}
		if pickErr != nil {
			return "", fmt.Errorf("牌组抽取失败: %w", pickErr)
		}
	} else {
		deckGroup, err := getDeckGroup(deckInfo, deckName)
		if err != nil {
			return "", err
		}
		if len(deckGroup) == 0 {
			return "", errors.New("牌组为空，请检查格式是否正确")
		}
		pool := DeckToRandomPool(deckGroup)
		if pool == nil {
			return "", errors.New("牌组为空，可能尚未加载完成")
		}
		key = pickChooserWithRand(pool, ctx.getChooserRand())
	}
	cmd, err := deckStringFormat(ctx, deckInfo, key)
	return cmd, err
}

func getDeckGroup(deckInfo *DeckInfo, deckName string) (deckGroup []string, err error) {
	deckGroup = deckInfo.DeckItems[deckName]
	if deckInfo.storage != nil {
		deckGroup, err = deckInfo.storage.materialize(deckName)
		if err != nil {
			return nil, err
		}
	}
	if !deckInfo.Cloud {
		return deckGroup, nil
	}

	// 含有云端内容时，查看是否需要补充
	cloudInfo, ok := deckInfo.CloudDeckItemInfos[deckName]
	if !ok {
		return deckGroup, nil
	}

	statusCode, newData, err := GetCloudContent(cloudInfo.OptionsUrls, "")
	if err != nil || statusCode != http.StatusOK {
		return deckGroup, nil //nolint:nilerr // Preserve cloud failure fallback to the local base.
	}
	cloudItems := make([]string, 0)
	err = json.Unmarshal(newData, &cloudItems)
	if err != nil {
		return deckGroup, nil //nolint:nilerr // Preserve cloud failure fallback to the local base.
	}
	deckGroup = append(deckGroup, cloudItems...)
	if cloudInfo.Distinct {
		// 内容去重
		tempSet := map[string]bool{}
		for _, item := range deckGroup {
			tempSet[item] = true
		}
		temp := make([]string, 0, len(tempSet))
		for item := range tempSet {
			temp = append(temp, item)
		}
		deckGroup = temp
	}
	return deckGroup, nil
}

func extractWeight(s string) (uint, string) {
	weight := int64(1)
	re := regexp.MustCompile(`^::(\d+)::`)
	m := re.FindStringSubmatch(s)
	if m != nil {
		weight, _ = strconv.ParseInt(m[1], 10, 64)
		s = s[len(m[0]):]
	}
	return uint(weight), s
}

func DeckToRandomPool(deck []string) *weighted.Chooser[string] {
	choices := []weighted.Choice[string]{}
	for _, i := range deck {
		weight, text := extractWeight(i)
		choices = append(choices, weighted.Choice[string]{Item: text, Weight: weight})
	}
	randomPool, _ := weighted.NewChooser(choices...)
	return randomPool
}

type ShuffleRandomPool struct {
	data   []weighted.Choice[string]
	totals []int
	max    int
}

var errShuffleRandomPoolExhausted = errors.New("shuffle random pool exhausted")

func NewChooser(choices ...weighted.Choice[string]) (*ShuffleRandomPool, error) {
	return NewChooserWithSource(globalRandSource, choices...)
}

func NewChooserWithSource(src ds.DiceSource, choices ...weighted.Choice[string]) (*ShuffleRandomPool, error) {
	shuffled := append([]weighted.Choice[string](nil), choices...)

	shuffleWithSource(src, len(shuffled), func(i, j int) {
		shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
	})

	totals := make([]int, len(shuffled))
	runningTotal := 0
	for i, c := range shuffled {
		weight := int(c.Weight)
		runningTotal += weight
		totals[i] = runningTotal
	}

	if runningTotal < 1 {
		return nil, errors.New("zero Choices with Weight >= 1")
	}

	return &ShuffleRandomPool{data: shuffled, totals: totals, max: runningTotal}, nil
}

// Pick returns a single weighted random Choice.Item from the Chooser.
//
// Utilizes the provided dice source.
func (c *ShuffleRandomPool) Pick() interface{} {
	return c.PickWithSource(globalRandSource)
}

func (c *ShuffleRandomPool) TryPickWithSource(src ds.DiceSource) (string, error) {
	if c == nil {
		return "", errors.New("shuffle random pool unavailable")
	}
	if len(c.data) == 0 || c.max < 1 {
		return "", errShuffleRandomPoolExhausted
	}

	r := randIntnFromSource(src, c.max) + 1
	i := searchInts(c.totals, r)

	theOne := c.data[i]
	weight := int(theOne.Weight)
	for j := i + 1; j < len(c.totals); j++ {
		c.totals[j] -= weight
	}
	c.max -= weight
	c.totals = append(c.totals[:i], c.totals[i+1:]...)
	c.data = append(c.data[:i], c.data[i+1:]...)
	return theOne.Item, nil
}

func (c *ShuffleRandomPool) PickWithSource(src ds.DiceSource) interface{} {
	item, err := c.TryPickWithSource(src)
	if err != nil {
		panic(err.Error())
	}
	return item
}

func searchInts(a []int, x int) int {
	// Possible further future optimization for searchInts via SIMD if we want
	// to write some Go assembly code: http://0x80.pl/articles/simd-search.html
	i, j := 0, len(a)
	for i < j {
		h := int(uint(i+j) >> 1) // avoid overflow when computing h
		if a[h] < x {
			i = h + 1
		} else {
			j = h
		}
	}
	return i
}

func DeckToShuffleRandomPool(deck []string) *ShuffleRandomPool {
	return DeckToShuffleRandomPoolWithSource(globalRandSource, deck)
}

func DeckToShuffleRandomPoolWithSource(src ds.DiceSource, deck []string) *ShuffleRandomPool {
	var choices []weighted.Choice[string]
	for _, i := range deck {
		weight, text := extractWeight(i)
		choices = append(choices, weighted.Choice[string]{Item: text, Weight: weight})
	}
	randomPool, _ := NewChooserWithSource(src, choices...)
	return randomPool
}

// extractExecuteContent 抽出需要执行代码的部分，支持嵌套，返回的第一项为匹配内容。第二项为剩余文本
func extractExecuteContent(s string) (string, string) {
	start := strings.Index(s, "[")
	if start == -1 {
		return "", ""
	}
	end := start
	count := 1
	for i := start + 1; i < len(s); i++ {
		switch s[i] {
		case '[':
			count++
		case ']':
			count--
		}
		if count == 0 {
			end = i
			break
		}
	}
	if end == 0 {
		return "", s
	}
	return s[start+1 : end], s[end+1:]
}

func (d *Dice) DeckCheckUpdate(deckInfo *DeckInfo) (string, string, string, error) {
	if len(deckInfo.UpdateUrls) == 0 {
		return "", "", "", errors.New("牌堆未提供更新链接")
	}

	statusCode, newData, err := GetCloudContent(deckInfo.UpdateUrls, deckInfo.Etag)
	if err != nil {
		return "", "", "", err
	}
	if statusCode == http.StatusNotModified {
		return "", "", "", errors.New("牌堆没有更新")
	}
	if statusCode != http.StatusOK {
		return "", "", "", errors.New("未获取到牌堆更新")
	}

	oldData, err := os.ReadFile(deckInfo.Filename)
	if err != nil {
		return "", "", "", err
	}

	// 内容预处理
	if isPrefixWithUtf8Bom(oldData) {
		oldData = oldData[3:]
	}
	oldDeck := strings.ReplaceAll(string(oldData), "\r\n", "\n")
	if isPrefixWithUtf8Bom(newData) {
		newData = newData[3:]
	}
	newDeck := strings.ReplaceAll(string(newData), "\r\n", "\n")

	temp, err := os.CreateTemp("", "new-*-"+filepath.Base(deckInfo.Filename))
	if err != nil {
		return "", "", "", err
	}
	defer func(temp *os.File) {
		_ = temp.Close()
	}(temp)

	_, err = temp.WriteString(newDeck)
	if err != nil {
		return "", "", "", err
	}
	return oldDeck, newDeck, temp.Name(), nil
}

func (d *Dice) DeckUpdate(deckInfo *DeckInfo, tempFileName string) error {
	d.deckLoadMu.Lock()
	defer d.deckLoadMu.Unlock()
	newData, err := os.ReadFile(tempFileName)
	_ = os.Remove(tempFileName)
	if err != nil {
		return err
	}
	if len(newData) == 0 {
		return errors.New("new data is empty")
	}
	// 更新牌堆
	next := newDeckInfo()
	next.Filename, next.PackageID = deckInfo.Filename, deckInfo.PackageID
	// The existing parsers decide whether omitted update metadata is retained.
	next.StoreID, next.Etag = deckInfo.StoreID, deckInfo.Etag
	ok := parseDeck(d, deckInfo.Filename, newData, next)
	if !ok {
		d.Logger.Errorf("牌堆“%s”更新失败，无法解析获取到的牌堆数据", deckInfo.Name)
		return errors.New("无法解析获取到的牌堆数据")
	}

	// 更新牌堆，验证文件路径在牌堆目录内以防止路径穿越
	decksDirAbs, err := filepath.Abs("data/decks")
	if err != nil {
		return fmt.Errorf("获取牌堆目录绝对路径失败: %w", err)
	}
	filenameAbs, err := filepath.Abs(deckInfo.Filename)
	if err != nil {
		return fmt.Errorf("获取牌堆文件绝对路径失败: %w", err)
	}
	if !strings.HasPrefix(filenameAbs, decksDirAbs+string(filepath.Separator)) {
		return fmt.Errorf("deck filename %q is outside decks directory", deckInfo.Filename)
	}
	if next.Name == "" {
		next.Name = filepath.Base(next.Filename)
	}
	next.setSourceFingerprint(newData)
	d.compactDeck(next)
	err = replaceDeckSource(filenameAbs, newData)
	if err != nil {
		closeDecks(d, []*DeckInfo{next})
		d.Logger.Errorf("牌堆“%s”更新时保存文件出错，%s", deckInfo.Name, err.Error())
		return err
	}
	d.saveDeckDiskCache(next)
	decks := d.activeDecksSnapshot()
	found := false
	for i, old := range decks {
		if old.Filename == deckInfo.Filename {
			decks[i] = next
			found = true
		} else if old.storage != nil {
			old.storage.retain()
		}
	}
	if !found {
		decks = append(decks, next)
	}
	d.publishDecks(decks)
	d.Logger.Infof("牌堆“%s”更新成功", deckInfo.Name)
	return nil
}

func (d *Dice) DeckDownload(name string, ext string, url string, hash map[string]string) error {
	if len(url) == 0 {
		return errors.New("未提供下载链接")
	}
	statusCode, data, err := GetCloudContent([]string{url}, "")
	if err != nil {
		return err
	}
	if statusCode != http.StatusOK {
		return errors.New("无法获取牌堆内容")
	}

	// TODO 检查 hash

	// 内容预处理
	if isPrefixWithUtf8Bom(data) {
		data = data[3:]
	}
	deck := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))

	// TODO 检查签名

	target := filepath.Join("data/decks", name+ext)
	_, err = os.Stat(target)
	if !errors.Is(err, os.ErrNotExist) {
		d.Logger.Errorf("牌堆“%s”下载时检查到同名文件", name)
		return errors.New("存在文件名相同的牌堆")
	}
	err = os.WriteFile(target, deck, 0755)
	if err != nil {
		d.Logger.Errorf("牌堆“%s”下载时保存文件出错，%s", name, err.Error())
		return err
	}
	d.Logger.Infof("牌堆“%s”下载成功", name)
	DeckReload(d)
	d.MarkModified()
	return nil
}
