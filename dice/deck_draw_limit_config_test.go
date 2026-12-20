//nolint:testpackage // Exercise config loading together with internal defaults.
package dice

import "testing"

func TestLoadYamlConfigDeckDrawLimit(t *testing.T) {
	tests := []struct {
		name string
		data string
		want int64
	}{
		{name: "旧配置缺少字段", data: "configVersion: 1\n", want: DefaultConfig.MaxDeckDrawCount},
		{name: "零值使用默认值", data: "configVersion: 1\nmaxDeckDrawCount: 0\n", want: DefaultConfig.MaxDeckDrawCount},
		{name: "保留自定义值", data: "configVersion: 1\nmaxDeckDrawCount: 37\n", want: 37},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var config Config
			if err := config.LoadYamlConfig([]byte(tt.data)); err != nil {
				t.Fatalf("LoadYamlConfig: %v", err)
			}
			if config.MaxDeckDrawCount != tt.want {
				t.Fatalf("MaxDeckDrawCount = %d, want %d", config.MaxDeckDrawCount, tt.want)
			}
		})
	}
}
