//nolint:testpackage
package dice

import (
	"os"
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"sealdice-core/message"
)

func TestGocqLocalAssetConversion(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, dir)
	}
	const name = "card #1.png"
	if err := os.WriteFile(name, []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}
	fileURL, err := message.ResolveLocalFileURL(name)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ input, want string }{
		{"[图:" + name + "]", "[CQ:image,file=" + fileURL + "]"},
		{"[CQ:image,file=" + name + "]", "[CQ:image,file=" + fileURL + "]"},
		{"[图:missing.png]", "[找不到图片/文件]"},
		{"[CQ:image,file=missing.png]", "[CQ码找不到文件]"},
		{"[图:" + dir + "-other.png]", "[图片/文件指向的不是当前程序目录或临时文件目录，已禁止]"},
		{"[CQ:image,file=" + dir + "-other.png]", "[CQ码读取的不是当前目录文件或临时文件，可能是恶意行为，已禁止]"},
	} {
		if got := textAssetsConvert(tc.input); got != tc.want {
			t.Errorf("textAssetsConvert(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestConvertSealMsgToMessageChainUsesFileElementURL(t *testing.T) {
	fileURL := "file:///absolute/path/document.txt"
	chain, cqMessage := convertSealMsgToMessageChain([]message.IMessageElement{
		&message.FileElement{File: "document.txt", URL: fileURL},
	})

	if len(chain) != 1 {
		t.Fatalf("message chain length = %d, want 1", len(chain))
	}
	if got := gjson.GetBytes(chain[0].Data, "file").String(); got != fileURL {
		t.Fatalf("OneBot file value = %q, want %q", got, fileURL)
	}
	if !strings.Contains(cqMessage, "file="+fileURL) {
		t.Fatalf("CQ message = %q, want absolute file URL", cqMessage)
	}
}

func TestConvertSealMsgToMessageChainNormalizesSharedFileURI(t *testing.T) {
	const escapedPath = "/shared/log%20with%20%23%25.txt"
	const wantURI = "file://" + escapedPath
	tests := []struct {
		name    string
		element message.FileElement
	}{
		{
			name:    "URL",
			element: message.FileElement{File: "log with #%.txt", URL: "files://" + escapedPath},
		},
		{
			name:    "File fallback",
			element: message.FileElement{File: "files://" + escapedPath},
		},
		{
			name:    "uppercase scheme",
			element: message.FileElement{URL: "FILES://" + escapedPath},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			chain, cqMessage := convertSealMsgToMessageChain([]message.IMessageElement{&test.element})
			if len(chain) != 1 || chain[0].Type != "file" {
				t.Fatalf("message chain = %#v, want one file segment", chain)
			}
			if got := gjson.GetBytes(chain[0].Data, "file").String(); got != wantURI {
				t.Fatalf("OneBot file value = %q, want %q", got, wantURI)
			}
			if want := "[CQ:file,file=" + wantURI + "]"; cqMessage != want {
				t.Fatalf("CQ message = %q, want %q", cqMessage, want)
			}
		})
	}
}

func TestConvertSealMsgToMessageChainPreservesDefaultResourceParameters(t *testing.T) {
	elements := message.ConvertStringMessage("[CQ:video,file=opaque-video-id,cache=0,timeout=30]")
	if len(elements) != 1 {
		t.Fatalf("element count = %d, want 1", len(elements))
	}

	chain, _ := convertSealMsgToMessageChain(elements)
	if len(chain) != 1 || chain[0].Type != "video" {
		t.Fatalf("message chain = %#v, want one video segment", chain)
	}
	data := gjson.ParseBytes(chain[0].Data)
	if data.Get("file").String() != "opaque-video-id" ||
		data.Get("cache").String() != "0" ||
		data.Get("timeout").String() != "30" {
		t.Fatalf("video data was changed: %s", chain[0].Data)
	}
}
