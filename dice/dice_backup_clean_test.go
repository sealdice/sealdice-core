package dice //nolint:testpackage

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"sealdice-core/utils/crypto"
)

func makeValidBackupName(stamp string, auto bool, sel uint64) string {
	base := "bak_" + stamp
	if auto {
		base += "_auto"
	}
	base += "_r" + strconv.FormatUint(sel, 16)
	hash := crypto.CalculateSHA512Str([]byte(base))[:8]
	return base + "_" + hash + ".zip"
}

func writeFileWithModTime(t *testing.T, path string, modTime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte("test-content"), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
}

func writeValidZipWithModTime(t *testing.T, path string, modTime time.Time) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("create zip %s: %v", path, err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("backup_info.json")
	if err != nil {
		_ = zw.Close()
		_ = f.Close()
		t.Fatalf("create zip entry %s: %v", path, err)
	}
	if _, err := w.Write([]byte(`{"ok":true}`)); err != nil {
		_ = zw.Close()
		_ = f.Close()
		t.Fatalf("write zip entry %s: %v", path, err)
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		t.Fatalf("close zip writer %s: %v", path, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close zip file %s: %v", path, err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
}

func assertExists(t *testing.T, path string, want bool) {
	t.Helper()
	_, err := os.Stat(path)
	exists := err == nil
	if exists != want {
		t.Fatalf("file %s exists=%v, want %v (err=%v)", filepath.Base(path), exists, want, err)
	}
}

func TestBackupCleanByCountIgnoresUnrelatedAndTempFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(BackupDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", BackupDir, err)
	}

	now := time.Now()
	validOld := makeValidBackupName("260101_010000", false, 0x1f)
	validMid := makeValidBackupName("260102_010000", true, 0x1f)
	validNew := makeValidBackupName("260103_010000", true, 0x1f)

	// 无关文件既有最老的（防止误删），也有最新的（防止占用保留名额导致有效备份被多删）；
	// 同时包含一个文件名合法但内容不完整/仍在写入的 .zip，确保不会挤占可用备份保留名额。
	oldNotes := "README.txt"
	badHashZip := "bak_260101_020000_r1f_deadbeef.zip"
	tmpIncomplete := validNew + ".tmp"
	incompleteValidNameZip := makeValidBackupName("260104_010000", true, 0x1f)
	newestUserFile := "manual_notes.txt"

	writeFileWithModTime(t, filepath.Join(BackupDir, oldNotes), now.Add(-5*time.Hour))
	writeValidZipWithModTime(t, filepath.Join(BackupDir, validOld), now.Add(-4*time.Hour))
	writeFileWithModTime(t, filepath.Join(BackupDir, badHashZip), now.Add(-3*time.Hour))
	writeValidZipWithModTime(t, filepath.Join(BackupDir, validMid), now.Add(-2*time.Hour))
	writeFileWithModTime(t, filepath.Join(BackupDir, tmpIncomplete), now.Add(-90*time.Minute))
	writeValidZipWithModTime(t, filepath.Join(BackupDir, validNew), now.Add(-1*time.Hour))
	writeFileWithModTime(t, filepath.Join(BackupDir, incompleteValidNameZip), now.Add(-10*time.Minute))
	writeFileWithModTime(t, filepath.Join(BackupDir, newestUserFile), now.Add(-5*time.Minute))

	dm := &DiceManager{
		BackupCleanStrategy:  BackupCleanStrategyByCount,
		BackupCleanKeepCount: 2,
		BackupCleanTrigger:   BackupCleanTriggerRotate,
	}

	if err := dm.BackupClean(true); err != nil {
		t.Fatalf("BackupClean(ByCount): %v", err)
	}

	// 仅最旧的 1 份有效备份应被删除，保留最新的 2 份完整有效备份。
	assertExists(t, filepath.Join(BackupDir, validOld), false)
	assertExists(t, filepath.Join(BackupDir, validMid), true)
	assertExists(t, filepath.Join(BackupDir, validNew), true)

	// 所有无关文件、错误校验和文件、临时文件及未完成 ZIP 都必须原样保留且不挤占名额。
	assertExists(t, filepath.Join(BackupDir, oldNotes), true)
	assertExists(t, filepath.Join(BackupDir, badHashZip), true)
	assertExists(t, filepath.Join(BackupDir, tmpIncomplete), true)
	assertExists(t, filepath.Join(BackupDir, incompleteValidNameZip), true)
	assertExists(t, filepath.Join(BackupDir, newestUserFile), true)
}

func TestBackupCleanByTimeIgnoresUnrelatedAndTempFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(BackupDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", BackupDir, err)
	}

	now := time.Now()
	expiredBackup := makeValidBackupName("250101_010000", true, 0x1)
	freshBackup := makeValidBackupName("260103_010000", false, 0x1)
	expiredNote := "keep_me.txt"
	expiredTmp := expiredBackup + ".tmp"

	writeFileWithModTime(t, filepath.Join(BackupDir, expiredNote), now.Add(-72*time.Hour))
	writeFileWithModTime(t, filepath.Join(BackupDir, expiredTmp), now.Add(-72*time.Hour))
	writeValidZipWithModTime(t, filepath.Join(BackupDir, expiredBackup), now.Add(-72*time.Hour))
	writeValidZipWithModTime(t, filepath.Join(BackupDir, freshBackup), now.Add(-1*time.Hour))

	dm := &DiceManager{
		BackupCleanStrategy: BackupCleanStrategyByTime,
		BackupCleanKeepDur:  24 * time.Hour,
		BackupCleanTrigger:  BackupCleanTriggerCron,
	}

	if err := dm.BackupClean(false); err != nil {
		t.Fatalf("BackupClean(ByTime): %v", err)
	}

	assertExists(t, filepath.Join(BackupDir, expiredBackup), false)
	assertExists(t, filepath.Join(BackupDir, freshBackup), true)
	assertExists(t, filepath.Join(BackupDir, expiredNote), true)
	assertExists(t, filepath.Join(BackupDir, expiredTmp), true)
}

func TestParseBackupFilename(t *testing.T) {
	validManual := makeValidBackupName("260101_010203", false, 0x1)
	if sel, ok := ParseBackupFilename(validManual); !ok || sel != 0x1 {
		t.Fatalf("ParseBackupFilename(%q) = (%#x, %v), want (0x1, true)", validManual, sel, ok)
	}

	validAuto := makeValidBackupName("260101_010203", true, 0x3f)
	if sel, ok := ParseBackupFilename(validAuto); !ok || sel != 0x3f {
		t.Fatalf("ParseBackupFilename(%q) = (%#x, %v), want (0x3f, true)", validAuto, sel, ok)
	}

	for _, invalid := range []string{
		"",
		"README.txt",
		".DS_Store",
		validAuto + ".tmp",
		"bak_260101_010203_r1_deadbeef.zip",
		"../" + validManual,
		`..\` + validManual,
	} {
		if IsValidBackupFilename(invalid) {
			t.Errorf("IsValidBackupFilename(%q) = true, want false", invalid)
		}
	}
}
