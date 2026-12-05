package procs_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"sealdice-core/utils/procs"
)

func TestHelperProcess(t *testing.T) {
	if os.Getenv("PROCS_TEST_HELPER") != "1" {
		return
	}
	_, _ = fmt.Fprintln(os.Stdout, "stdout-final-line")
	_, _ = fmt.Fprintln(os.Stderr, "stderr-final-line")
	os.Exit(1)
}

func TestProcessWaitDrainsOutputAndStopAfterExit(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Quote path with forward slashes so go-shlex preserves Windows paths cleanly.
	cmd := fmt.Sprintf(`"%s" -test.run=^TestHelperProcess$`, filepath.ToSlash(exe))
	p := procs.NewProcess(cmd)
	p.Env = append(os.Environ(), "PROCS_TEST_HELPER=1")

	var mu sync.Mutex
	var lines []string
	var stopErr error
	p.OutputHandler = func(line string, _type string) string {
		trimmed := strings.TrimSpace(line)
		mu.Lock()
		lines = append(lines, _type+":"+trimmed)
		mu.Unlock()
		if trimmed == "stderr-final-line" {
			// Exercise Stop() racing with a child that has already exited on its own.
			if err := p.Stop(); err != nil {
				mu.Lock()
				stopErr = err
				mu.Unlock()
			}
		}
		return ""
	}

	if err := p.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if err := p.Wait(); err == nil {
		t.Fatal("expected non-zero exit error from helper process")
	}
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop after Wait failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if stopErr != nil {
		t.Fatalf("Stop during output callback failed: %v", stopErr)
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"stdout:stdout-final-line", "stderr:stderr-final-line"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("Wait returned before output drained; missing %q in:\n%s", want, joined)
		}
	}
}
