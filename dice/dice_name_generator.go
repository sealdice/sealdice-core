package dice

import (
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/xuri/excelize/v2"

	"sealdice-core/logger"
	"sealdice-core/utils/weighted"
)

type NamesGenerator struct {
	NamesInfo map[string]map[string][]string
}

func (ng *NamesGenerator) Load() {
	_ = os.MkdirAll("./data/names", 0755)

	nameInfo := map[string]map[string][]string{}
	ng.NamesInfo = nameInfo

	for _, fn := range []string{"./data/names/names.xlsx", "./data/names/names-dnd.xlsx"} {
		f, err := excelize.OpenFile(fn)
		if err != nil {
			logger.M().Warn("加载names信息出错", fn, err)
			continue
		}

		for _, sheetName := range f.GetSheetList() {
			words := map[string][]string{}
			columns, err := f.Cols(sheetName)
			if err == nil {
				for columns.Next() {
					column, _ := columns.Rows()
					if len(column) > 0 {
						// 首行为标题，如“男性名” 其他行为内容，如”济民 珍祥“
						name := column[0]
						var values []string
						for _, i := range column[1:] {
							if i == "" {
								break
							}
							values = append(values, i)
						}
						// values := column[1:] // 注意行数是以最大行数算的，所以会出现很多空行，不能这样取
						words[name] = values
					}
				}
			}
			nameInfo[sheetName] = words
		}

		if err := f.Close(); err != nil {
			logger.M().Error("NamesGenerator.Load", err)
		}
	}
}

// parseNameWeight 只对小数四舍五入，保留整数精度。负数和无效值使用默认权重 1。
func parseNameWeight(raw string) uint {
	if strings.Contains(raw, ".") {
		if w, err := strconv.ParseFloat(raw, 64); err == nil && w >= 0 && w < float64(math.MaxInt) {
			return uint(math.Round(w))
		}
	} else if w, err := strconv.Atoi(raw); err == nil && w >= 0 {
		return uint(w)
	}
	return 1
}

func (ng *NamesGenerator) NameGenerate(rule string) string {
	// 规则说明:
	// 基本形式为 {sheetName:columnName} 例如 {中文:姓氏}
	// 权重扩展 {中文:姓氏@姓氏权重}
	// 位置扩展 {英文:名字} ({英文:名字中文#英文:名字.index}) 意思是在“名字中文”这一列中取值，行数与“名字”这一列的行数相同

	re := regexp.MustCompile(`\{[^}]+}`)
	tmpVars := map[string]int{}

	getList := func(inner string) []string {
		// TODO: 可在ng加缓存优化速度
		sp := strings.Split(inner, ":")
		if len(sp) > 1 {
			m, exists := ng.NamesInfo[sp[0]]
			if exists {
				lst, exists := m[sp[1]]
				if exists {
					return lst
				}
			}
		}
		return []string{}
	}

	parseWeight := func(inner string) (c *weighted.Chooser[int], restText string, err error) {
		// TODO: 可加缓存，避免每次解析
		sp := strings.SplitN(inner, "@", 2)
		var choices []weighted.Choice[int]
		if len(sp) > 1 {
			lst := getList(sp[0])
			weightLst := getList(sp[1])

			// 取最小的，防止越界
			choices = make([]weighted.Choice[int], min(len(lst), len(weightLst)))
			for index := range choices {
				choices[index] = weighted.Choice[int]{Item: index, Weight: parseNameWeight(weightLst[index])}
			}
			restText = sp[0]
		} else {
			// 这里注意一点，如果遇到 {英文:名字中文#英文:名字.index} 这样的格式，choices会是空的
			// 但是没关系，因为不需要生成带权随机器
			lst := getList(inner)
			choices = make([]weighted.Choice[int], len(lst))
			for index := range choices {
				choices[index] = weighted.Choice[int]{Item: index, Weight: 1}
			}
			restText = inner
		}

		if len(choices) != 0 {
			c, err = weighted.NewChooser(choices...)
		}
		return c, restText, err
	}

	parseInner := func(inner string, c *weighted.Chooser[int]) string {
		sp := strings.Split(inner, "#")
		if len(sp) > 1 {
			// 读取位置流程
			index := tmpVars[sp[1]]
			lst := getList(sp[0])
			if index < len(lst) {
				return lst[index]
			}
		} else {
			// 正常流程
			lst := getList(inner)
			if len(lst) == 0 {
				tmpVars[inner+".index"] = 0
				return ""
			}
			index := pickChooserWithSource(c, globalRandSource) // 取得权重
			tmpVars[inner+".index"] = index
			return lst[index]
		}
		return ""
	}

	var result strings.Builder
	lastLeft := 0
	for _, i := range re.FindAllStringIndex(rule, -1) {
		var c *weighted.Chooser[int]
		var err error
		inner := rule[i[0]+1 : i[1]-1]
		result.WriteString(rule[lastLeft:i[0]])
		c, inner, err = parseWeight(inner)
		if err != nil {
			result.WriteString("<语句错误>")
		} else {
			result.WriteString(parseInner(inner, c))
		}
		lastLeft = i[1]
	}

	result.WriteString(rule[lastLeft:])
	return result.String()
}
