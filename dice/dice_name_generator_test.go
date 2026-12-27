package dice //nolint:testpackage

import (
	"math"
	"strconv"
	"testing"
)

func TestParseNameWeight(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want uint
	}{
		{"73.9", 74},
		{"5.5", 6},
		{"28.5", 29},
		{"28.49", 28},
		{"0.5", 1},
		{"0.4", 0},
		{"0.0", 0},
		{"0", 0},
		{"9520", 9520},
		{strconv.Itoa(math.MaxInt), math.MaxInt},
		{"-5", 1},
		{"-0.4", 1},
		{"", 1},
		{"abc", 1},
		{"NaN", 1},
		{"+Inf", 1},
		{"1.2.3", 1},
		{"1.0e999", 1},
		{"99999999999999999999.5", 1},
	} {
		if got := parseNameWeight(tc.raw); got != tc.want {
			t.Errorf("parseNameWeight(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestNameGenerateDecimalWeights(t *testing.T) {
	ng := &NamesGenerator{NamesInfo: map[string]map[string][]string{
		"s": {
			"name":   {"甲", "乙"},
			"alias":  {"A", "B"},
			"given":  {"明"},
			"weight": {"0.4", "0.5"},
		},
	}}
	const weightedName = "{s:name@s:weight}"
	const withAlias = weightedName + "{s:alias#s:name.index}"
	if got := ng.NameGenerate(withAlias); got != "乙B" {
		t.Fatalf("NameGenerate() = %q, want 乙B", got)
	}

	ng.NamesInfo["s"]["weight"] = []string{"0.1", "0.2"}
	for _, rule := range []string{weightedName, withAlias, weightedName + "{s:given}", "{s:given}" + weightedName} {
		if got := ng.NameGenerate(rule); got != "<语句错误>" {
			t.Errorf("NameGenerate(%q) = %q, want <语句错误>", rule, got)
		}
	}
}
