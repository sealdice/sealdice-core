package dice //nolint:testpackage

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"sealdice-core/logger"
)

func setupMinimalBackupEnv(t *testing.T) (*DiceManager, string) {
	t.Helper()
	t.Chdir(t.TempDir())

	dataDir := filepath.Join("data", "default")
	if err := os.MkdirAll(filepath.Join(dataDir, "configs"), 0o755); err != nil {
		t.Fatalf("mkdir configs: %v", err)
	}

	writeDummy := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("test"), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	writeDummy(filepath.Join("data", "dice.yaml"))
	writeDummy(filepath.Join(dataDir, "serve.yaml"))
	writeDummy(filepath.Join(dataDir, "configs", "text-template.yaml"))

	// 创建真实的 SQLite 文件，让 FlushWAL 与 backup(data.db / data-logs.db) 都能正常执行。
	dbPath := filepath.Join(dataDir, "data.db")
	db, err := newMockDatabaseOperator(dbPath)
	if err != nil {
		t.Fatalf("newMockDatabaseOperator: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	writeDummy(filepath.Join(dataDir, "data-logs.db"))

	d := &Dice{
		BaseConfig: BaseConfig{
			Name:    "default",
			DataDir: dataDir,
		},
		Logger:      logger.M(),
		DBOperator:  db,
		ImSession:   &IMSession{},
		ExtRegistry: new(SyncMap[string, *ExtInfo]),
	}
	dm := &DiceManager{
		Dice: d,
	}
	return dm, dataDir
}

func TestBackupDoesNotPanicWhenOptionalDirsMissing(t *testing.T) {
	dm, _ := setupMinimalBackupEnv(t)

	// 故意不创建 data/decks、data/helpdoc、data/censor、data/names、data/images、
	// data/default/extensions/reply、data/default/scripts、data/default/extensions。
	backupPath, err := dm.Backup(BackupSelectionAll, false)
	if err != nil {
		t.Fatalf("Backup(BackupSelectionAll) returned error with missing optional dirs: %v", err)
	}
	if backupPath == "" {
		t.Fatal("expected non-empty backup zip path")
	}
	if _, statErr := os.Stat(backupPath); statErr != nil {
		t.Fatalf("expected backup zip %q to exist: %v", backupPath, statErr)
	}
}

func TestBackupDoesNotPanicWhenOnlySomeOptionalDirsExistOrAreFiles(t *testing.T) {
	dm, dataDir := setupMinimalBackupEnv(t)

	// 让 data/decks 存在，但 extensions/reply、scripts 是普通文件而非目录，extensions 缺失。
	if err := os.MkdirAll(filepath.Join("data", "decks"), 0o755); err != nil {
		t.Fatalf("mkdir decks: %v", err)
	}
	if err := os.WriteFile(filepath.Join("data", "decks", "sample.yaml"), []byte("deck: 1"), 0o600); err != nil {
		t.Fatalf("write deck: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "scripts"), []byte("not-a-dir"), 0o600); err != nil {
		t.Fatalf("write scripts file: %v", err)
	}

	backupPath, err := dm.Backup(BackupSelectionAll, false)
	if err != nil {
		t.Fatalf("Backup returned unexpected error: %v", err)
	}
	if _, statErr := os.Stat(backupPath); statErr != nil {
		t.Fatalf("expected backup zip %q to exist: %v", backupPath, statErr)
	}
}

func TestStatOptionalBackupDirPropagatesNonNotExistErrors(t *testing.T) {
	tmpDir := t.TempDir()
	regFile := filepath.Join(tmpDir, "not-a-dir")
	if err := os.WriteFile(regFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write regFile: %v", err)
	}

	if isDir, err := statOptionalBackupDir(os.Stat, tmpDir); err != nil || !isDir {
		t.Fatalf("existing dir = (%v, %v), want (true, nil)", isDir, err)
	}
	if isDir, err := statOptionalBackupDir(os.Stat, regFile); err != nil || isDir {
		t.Fatalf("regular file = (%v, %v), want (false, nil)", isDir, err)
	}
	if isDir, err := statOptionalBackupDir(os.Stat, filepath.Join(tmpDir, "missing")); err != nil || isDir {
		t.Fatalf("missing path = (%v, %v), want (false, nil)", isDir, err)
	}

	permErr := fs.ErrPermission
	if isDir, err := statOptionalBackupDir(func(string) (fs.FileInfo, error) {
		return nil, permErr
	}, tmpDir); isDir || !errors.Is(err, permErr) {
		t.Fatalf("permission error = (%v, %v), want (false, ErrPermission)", isDir, err)
	}
}
