//nolint:testpackage // 测试需要直接验证包内多后端上传重试逻辑。
package storylog

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"
)

func readMultipartFilePayload(t *testing.T, r *http.Request) []byte {
	t.Helper()
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		t.Fatalf("ParseMultipartForm: %v", err)
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		t.Fatalf("FormFile(file): %v", err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(file)
	if err != nil {
		t.Fatalf("ReadAll(file): %v", err)
	}
	return data
}

func TestUploadToSealBackendsV1RetriesWithIdenticalPayload(t *testing.T) {
	wantPayload := []byte("v1-zlib-compressed-story-log-payload-1234567890")
	var firstGot, secondGot []byte

	unreachable := httptest.NewServer(http.NotFoundHandler())
	unreachableURL := unreachable.URL + "/dice/api/log"
	unreachable.Close()

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstGot = readMultipartFilePayload(t, r)
		http.Error(w, "primary unavailable", http.StatusInternalServerError)
	}))
	defer primary.Close()

	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondGot = readMultipartFilePayload(t, r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"url":"https://backup.example/log?key=v1#pass"}`))
	}))
	defer backup.Close()

	env := UploadEnv{
		LogName:   "test-v1",
		UniformID: "QQ:12345",
		Version:   StoryVersionV1,
		Backends:  []string{"", unreachableURL, primary.URL + "/dice/api/log", backup.URL + "/dice/api/log"},
		Log:       zap.NewNop().Sugar(),
	}

	gotURL := uploadToSealBackends(env, wantPayload)
	if gotURL != "https://backup.example/log?key=v1#pass" {
		t.Fatalf("gotURL = %q, want backup url", gotURL)
	}
	if !bytes.Equal(firstGot, wantPayload) {
		t.Fatalf("primary payload len=%d, want %d", len(firstGot), len(wantPayload))
	}
	if !bytes.Equal(secondGot, wantPayload) {
		t.Fatalf("backup payload = %q (len=%d), want %q (len=%d)", secondGot, len(secondGot), wantPayload, len(wantPayload))
	}
}

func TestParquetUploadToSealBackendsV105RetriesWithIdenticalPayload(t *testing.T) {
	wantPayload := []byte("PAR1-v105-parquet-story-log-payload-abcdefg")
	var firstGot, secondGot []byte

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstGot = readMultipartFilePayload(t, r)
		http.Error(w, "primary unavailable", http.StatusBadGateway)
	}))
	defer primary.Close()

	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondGot = readMultipartFilePayload(t, r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"url":"https://backup.example/log?key=v105#pass"}`))
	}))
	defer backup.Close()

	env := UploadEnv{
		LogName:   "test-v105",
		UniformID: "QQ:12345",
		Version:   StoryVersionV105,
		Backends:  []string{primary.URL + "/dice/api/log", backup.URL + "/dice/api/log"},
		Log:       zap.NewNop().Sugar(),
	}

	gotURL := parquetUploadToSealBackends(env, wantPayload)
	if gotURL != "https://backup.example/log?key=v105#pass" {
		t.Fatalf("gotURL = %q, want backup url", gotURL)
	}
	if !bytes.Equal(firstGot, wantPayload) {
		t.Fatalf("primary payload len=%d, want %d", len(firstGot), len(wantPayload))
	}
	if !bytes.Equal(secondGot, wantPayload) {
		t.Fatalf("backup payload = %q (len=%d), want %q (len=%d)", secondGot, len(secondGot), wantPayload, len(wantPayload))
	}
}
