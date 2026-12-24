package kvfile //nolint:testpackage // 需要访问未导出的 getRef/files 内部结构

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dop251/goja_nodejs/cloudflarekv/store"
	"github.com/glebarez/sqlite"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"

	"sealdice-core/utils/dboperator/gormkv"
)

var (
	_ store.NamespaceStore = (*SplitStore)(nil)
	_ store.StreamGetter   = (*SplitStore)(nil)
	_ store.StreamPutter   = (*SplitStore)(nil)
)

type testHarness struct {
	small *gormkv.Repository
	be    *Backend
	store *SplitStore
	db    *gorm.DB
	now   time.Time
}

func newTestHarness(t *testing.T, threshold int64) *testHarness {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	h := &testHarness{
		db:  db,
		now: time.Now().UTC().Truncate(time.Second),
	}
	clock := func() time.Time { return h.now }
	smallBackend, err := gormkv.NewBackend(gormkv.BackendOptions{
		DB:  db,
		Now: clock,
	})
	if err != nil {
		t.Fatalf("new gormkv backend: %v", err)
	}
	if err = smallBackend.AutoMigrate(); err != nil {
		t.Fatalf("gormkv automigrate: %v", err)
	}
	small, err := smallBackend.Namespace("testext")
	if err != nil {
		t.Fatalf("gormkv namespace: %v", err)
	}
	be, err := NewBackend(db, db, t.TempDir(), threshold)
	if err != nil {
		t.Fatalf("new backend: %v", err)
	}
	be.now = clock
	if err = be.AutoMigrate(); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	sp, err := be.Namespace(small, "testext")
	if err != nil {
		t.Fatalf("namespace: %v", err)
	}
	h.small = small
	h.be = be
	h.store = sp
	return h
}

func TestSmallValueStaysInDB(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	if err := h.store.Put(ctx, "cfg:a", []byte("hello"), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, hasRef, _ := h.store.getRef(ctx, "cfg:a"); hasRef {
		t.Fatal("small value must not create a file ref")
	}
	if _, ok, _ := h.small.Get(ctx, "cfg:a"); !ok {
		t.Fatal("small value must live in the small store")
	}
	got, found, err := h.store.Get(ctx, "cfg:a")
	if err != nil || !found || string(got.Value) != "hello" {
		t.Fatalf("get small = %q found=%v err=%v", got.Value, found, err)
	}
}

func TestLargeValuePromotesToFile(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	big := bytes.Repeat([]byte("A"), 1024*1024)
	if err := h.store.Put(ctx, "blob:x", big, store.PutOptions{
		Metadata:      map[string]any{"kind": "avatar"},
		ExpirationTTL: 3600 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	ref, hasRef, err := h.store.getRef(ctx, "blob:x")
	if err != nil || !hasRef {
		t.Fatalf("large value must create a ref: %v", err)
	}
	if ref.Size != int64(len(big)) {
		t.Fatalf("ref size = %d want %d", ref.Size, len(big))
	}
	if ref.ExpiresAt == nil {
		t.Fatal("expiration must be recorded")
	}
	if _, ok, _ := h.small.Get(ctx, "blob:x"); ok {
		t.Fatal("large value must not remain in small store")
	}
	// Body file must exist.
	if _, err = h.be.files.OpenBodyFile("testext", bodyFileNameForRef(ref)); err != nil {
		t.Fatalf("body missing: %v", err)
	}
	// Get reads whole value back.
	rec, found, err := h.store.Get(ctx, "blob:x")
	if err != nil || !found || !bytes.Equal(rec.Value, big) {
		t.Fatalf("get large value mismatch found=%v err=%v", found, err)
	}
	var meta map[string]any
	if err := json.Unmarshal(rec.Metadata, &meta); err != nil || meta["kind"] != "avatar" {
		t.Fatalf("metadata not preserved: %v %v", meta, err)
	}
}

func TestPromoteDemoteOverwrite(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	big := bytes.Repeat([]byte("B"), 2048)

	// small -> large
	if err := h.store.Put(ctx, "k", []byte("small"), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Put(ctx, "k", big, store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	bigRef, hasRef, _ := h.store.getRef(ctx, "k")
	if !hasRef {
		t.Fatal("expected ref after promote")
	}
	if _, ok, _ := h.small.Get(ctx, "k"); ok {
		t.Fatal("small replica must be gone after promote")
	}

	// large -> small
	if err := h.store.Put(ctx, "k", []byte("tiny"), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, hasRef, _ := h.store.getRef(ctx, "k"); hasRef {
		t.Fatal("ref must be removed after demote")
	}
	if _, err := h.be.files.OpenBodyFile("testext", bodyFileNameForRef(bigRef)); !errors.Is(err, ErrBodyMissing) {
		t.Fatalf("body must be removed after demote, got %v", err)
	}
	rec, found, _ := h.store.Get(ctx, "k")
	if !found || string(rec.Value) != "tiny" {
		t.Fatalf("get after demote = %q found=%v", rec.Value, found)
	}
}

func TestLargeOverwriteReplacesValue(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	first := bytes.Repeat([]byte("A"), 4096)
	second := bytes.Repeat([]byte("B"), 8192)

	if err := h.store.Put(ctx, "k", first, store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	firstRef, _, _ := h.store.getRef(ctx, "k")
	if err := h.store.Put(ctx, "k", second, store.PutOptions{}); err != nil {
		t.Fatalf("overwriting a large value must succeed: %v", err)
	}
	secondRef, _, _ := h.store.getRef(ctx, "k")

	if firstRef.FileName == "" || secondRef.FileName == "" {
		t.Fatal("each version must record a body file name")
	}
	if firstRef.FileName == secondRef.FileName {
		t.Fatalf("overwrite must use a new body file, both are %q", firstRef.FileName)
	}

	rec, found, err := h.store.Get(ctx, "k")
	if err != nil || !found {
		t.Fatalf("get after overwrite: found=%v err=%v", found, err)
	}
	if !bytes.Equal(rec.Value, second) {
		t.Fatalf("value was not replaced, len=%d", len(rec.Value))
	}
	if _, err := h.be.files.OpenBodyFile("testext", firstRef.FileName); !errors.Is(err, ErrBodyMissing) {
		t.Fatalf("previous body must be removed, got %v", err)
	}
	if _, err := h.be.files.OpenBodyFile("testext", secondRef.FileName); err != nil {
		t.Fatalf("current body must exist: %v", err)
	}

	var refs int64
	if err := h.db.Model(&Ref{}).
		Where(clause.Eq{Column: clause.Column{Name: "namespace"}, Value: "testext"}).
		Where(clause.Eq{Column: clause.Column{Name: "key"}, Value: "k"}).
		Count(&refs).Error; err != nil {
		t.Fatal(err)
	}
	if refs != 1 {
		t.Fatalf("expected exactly one ref row, got %d", refs)
	}
	files, err := h.be.files.ListFiles("testext")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Name != secondRef.FileName {
		t.Fatalf("expected only the current body file, got %+v", files)
	}
}

func TestOpenCurrentBodyRetriesReplacedRef(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	if err := h.store.Put(ctx, "k", bytes.Repeat([]byte("A"), 4096), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	oldRef, _, _ := h.store.getRef(ctx, "k")
	if err := h.store.Put(ctx, "k", bytes.Repeat([]byte("B"), 4096), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	newRef, _, _ := h.store.getRef(ctx, "k")

	ref, file, err := h.store.openCurrentBody(ctx, oldRef)
	if err != nil {
		t.Fatalf("stale ref must resolve to the current body: %v", err)
	}
	defer file.Close()
	if ref.FileName != newRef.FileName {
		t.Fatalf("retry used %q, want %q", ref.FileName, newRef.FileName)
	}
}

func TestLargeOverwriteKeepsOldValueWhenRefWriteFails(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	old := bytes.Repeat([]byte("OLD"), 2048)
	if err := h.store.Put(ctx, "k", old, store.PutOptions{}); err != nil {
		t.Fatal(err)
	}

	h.db.Callback().Create().Before("gorm:create").Register("test:fail_ref_create", func(tx *gorm.DB) {
		if tx.Statement.Table == (Ref{}).TableName() {
			_ = tx.AddError(errors.New("injected ref write failure"))
		}
	})

	if err := h.store.Put(ctx, "k", bytes.Repeat([]byte("NEW"), 2048), store.PutOptions{}); err == nil {
		t.Fatal("expected the injected ref failure")
	}
	rec, found, err := h.store.Get(ctx, "k")
	if err != nil || !found || !bytes.Equal(rec.Value, old) {
		t.Fatalf("old value must survive a failed overwrite: found=%v err=%v len=%d", found, err, len(rec.Value))
	}
}

func TestPromoteKeepsSmallValueWhenRefWriteFails(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	if err := h.store.Put(ctx, "k", []byte("old-small"), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}

	h.db.Callback().Create().Before("gorm:create").Register("test:fail_ref_create", func(tx *gorm.DB) {
		if tx.Statement.Table == (Ref{}).TableName() {
			_ = tx.AddError(errors.New("injected ref write failure"))
		}
	})

	if err := h.store.Put(ctx, "k", bytes.Repeat([]byte("NEW"), 2048), store.PutOptions{}); err == nil {
		t.Fatal("expected the injected ref failure")
	}
	rec, found, err := h.store.Get(ctx, "k")
	if err != nil || !found || string(rec.Value) != "old-small" {
		t.Fatalf("small value must survive a failed promote: found=%v err=%v value=%q", found, err, rec.Value)
	}
}

func TestGetStreamLarge(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	big := bytes.Repeat([]byte("S"), 4096)
	if err := h.store.Put(ctx, "s", big, store.PutOptions{
		Metadata: map[string]any{"n": 1},
	}); err != nil {
		t.Fatal(err)
	}
	stream, found, err := h.store.GetStream(ctx, "s")
	if err != nil || !found {
		t.Fatalf("getstream %v %v", found, err)
	}
	if stream.Size != int64(len(big)) {
		t.Fatalf("stream size = %d", stream.Size)
	}
	got, err := io.ReadAll(stream.Body)
	_ = stream.Body.Close()
	if err != nil || !bytes.Equal(got, big) {
		t.Fatalf("stream content mismatch")
	}
	var meta map[string]any
	if err := json.Unmarshal(stream.Metadata, &meta); err != nil || meta["n"] != float64(1) {
		t.Fatalf("stream metadata: %v %v", meta, err)
	}
}

func TestGetStreamSmallWrapsBytes(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	if err := h.store.Put(ctx, "s", []byte("abc"), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	stream, found, err := h.store.GetStream(ctx, "s")
	if err != nil || !found {
		t.Fatalf("getstream small %v %v", found, err)
	}
	got, _ := io.ReadAll(stream.Body)
	_ = stream.Body.Close()
	if string(got) != "abc" {
		t.Fatalf("small stream = %q", got)
	}
}

func TestPutStreamSmallDemotesToDB(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	// Small streamed payload should end up in the small store, no file.
	if err := h.store.PutStream(ctx, "p", strings.NewReader("tiny"), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, hasRef, _ := h.store.getRef(ctx, "p"); hasRef {
		t.Fatal("small stream must not create a ref")
	}
	rec, found, _ := h.store.Get(ctx, "p")
	if !found || string(rec.Value) != "tiny" {
		t.Fatalf("demoted stream = %q found=%v", rec.Value, found)
	}
}

func TestPutStreamLargePromotes(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	big := bytes.Repeat([]byte("T"), 4096)
	if err := h.store.PutStream(ctx, "p", bytes.NewReader(big), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, hasRef, _ := h.store.getRef(ctx, "p"); !hasRef {
		t.Fatal("big stream must create a ref")
	}
	stream, found, _ := h.store.GetStream(ctx, "p")
	if !found {
		t.Fatal("not found")
	}
	got, _ := io.ReadAll(stream.Body)
	_ = stream.Body.Close()
	if !bytes.Equal(got, big) {
		t.Fatal("stream mismatch")
	}
}

func TestPutStreamLargeOverwriteReplacesValue(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	first := bytes.Repeat([]byte("A"), 4096)
	second := bytes.Repeat([]byte("B"), 8192)

	if err := h.store.PutStream(ctx, "p", bytes.NewReader(first), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.PutStream(ctx, "p", bytes.NewReader(second), store.PutOptions{}); err != nil {
		t.Fatalf("overwriting a large stream must succeed: %v", err)
	}
	rec, found, err := h.store.Get(ctx, "p")
	if err != nil || !found || !bytes.Equal(rec.Value, second) {
		t.Fatalf("stream overwrite: found=%v err=%v len=%d", found, err, len(rec.Value))
	}
}

func TestPutStreamDemotesExistingLargeValue(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	big := bytes.Repeat([]byte("B"), 4096)
	if err := h.store.Put(ctx, "p", big, store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	bigRef, _, _ := h.store.getRef(ctx, "p")

	if err := h.store.PutStream(ctx, "p", strings.NewReader("tiny"), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, hasRef, _ := h.store.getRef(ctx, "p"); hasRef {
		t.Fatal("ref must be removed when a stream demotes a large value")
	}
	if _, err := h.be.files.OpenBodyFile("testext", bodyFileNameForRef(bigRef)); !errors.Is(err, ErrBodyMissing) {
		t.Fatalf("body must be removed after stream demote, got %v", err)
	}
	rec, found, _ := h.store.Get(ctx, "p")
	if !found || string(rec.Value) != "tiny" {
		t.Fatalf("get after stream demote = %q found=%v", rec.Value, found)
	}
}

func TestLegacyRefWithoutFileNameReadsStableBody(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	body := []byte("legacy-body")
	if _, err := h.be.files.PutBody(ctx, "testext", "legacy", bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := h.db.Create(&Ref{
		Namespace: "testext",
		Key:       "legacy",
		Size:      int64(len(body)),
		FileName:  "",
		CreatedAt: now,
		UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}

	rec, found, err := h.store.Get(ctx, "legacy")
	if err != nil || !found || !bytes.Equal(rec.Value, body) {
		t.Fatalf("legacy ref read: found=%v err=%v value=%q", found, err, rec.Value)
	}
	if err := h.store.Delete(ctx, "legacy"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.be.files.OpenBody("testext", "legacy"); !errors.Is(err, ErrBodyMissing) {
		t.Fatalf("legacy body must be removed after delete, got %v", err)
	}
}

func TestCollectGarbageRemovesStaleUnreferencedFiles(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	if err := h.store.Put(ctx, "keep", bytes.Repeat([]byte("K"), 2048), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	ref, _, _ := h.store.getRef(ctx, "keep")

	dir := filepath.Join(h.be.files.root, "testext")
	orphan := filepath.Join(dir, "deadbeef-0123456789abcdef.bin")
	staleTmp := filepath.Join(dir, ".pending-0123456789abcdef.tmp")
	freshOrphan := filepath.Join(dir, "cafebabe-0123456789abcdef.bin")
	for _, path := range []string{orphan, staleTmp, freshOrphan} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	stale := time.Now().Add(-2 * time.Hour)
	for _, path := range []string{orphan, staleTmp, filepath.Join(dir, ref.FileName)} {
		if err := os.Chtimes(path, stale, stale); err != nil {
			t.Fatal(err)
		}
	}

	res, err := h.be.CollectGarbage(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if res.FilesDeleted != 2 {
		t.Fatalf("garbage collected %d files, want 2", res.FilesDeleted)
	}
	for _, path := range []string{orphan, staleTmp} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s must be removed, err=%v", path, err)
		}
	}
	if _, err := os.Stat(freshOrphan); err != nil {
		t.Fatalf("fresh orphan must be kept, err=%v", err)
	}
	if _, err := h.be.files.OpenBodyFile("testext", ref.FileName); err != nil {
		t.Fatalf("referenced body must be kept, err=%v", err)
	}
}

func TestListMergeAndPaginate(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	for i := range 7 {
		k := "k" + string(rune('a'+i))
		if i%2 == 0 { // even -> small
			if err := h.store.Put(ctx, k, []byte("x"), store.PutOptions{}); err != nil {
				t.Fatal(err)
			}
		} else { // odd -> large
			if err := h.store.Put(ctx, k, bytes.Repeat([]byte("x"), 2048), store.PutOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Full list, limit 3 pages.
	var names []string
	cursor := ""
	for {
		page, err := h.store.List(ctx, store.ListOptions{Limit: 3, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range page.Keys {
			names = append(names, k.Name)
		}
		if page.ListComplete {
			break
		}
		cursor = page.Cursor
		if cursor == "" {
			t.Fatal("incomplete page without cursor")
		}
	}
	want := []string{"ka", "kb", "kc", "kd", "ke", "kf", "kg"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("merged list = %v want %v", names, want)
	}
}

func TestSmallOverwriteKeepsOldOnMetadataError(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	if err := h.store.Put(ctx, "k", []byte("old"), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	err := h.store.Put(ctx, "k", []byte("new"), store.PutOptions{
		Metadata: map[string]any{"blob": strings.Repeat("x", gormkv.MaxMetadataBytes+10)},
	})
	if !errors.Is(err, gormkv.ErrMetadataTooLarge) {
		t.Fatalf("expected ErrMetadataTooLarge, got %v", err)
	}
	rec, found, err := h.store.Get(ctx, "k")
	if err != nil || !found || string(rec.Value) != "old" {
		t.Fatalf("old value must survive failed small overwrite: found=%v err=%v val=%q", found, err, rec.Value)
	}
}

func TestListPaginationOver1000SmallKeys(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	const total = 1005
	for i := range total {
		key := fmt.Sprintf("k%04d", i)
		if err := h.store.Put(ctx, key, []byte("v"), store.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	var got []string
	cursor := ""
	for {
		page, err := h.store.List(ctx, store.ListOptions{Limit: 1000, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range page.Keys {
			got = append(got, item.Name)
		}
		if page.ListComplete {
			break
		}
		if page.Cursor == "" || page.Cursor == cursor {
			t.Fatalf("expected advancing cursor on incomplete page, got %q", page.Cursor)
		}
		cursor = page.Cursor
	}
	if len(got) != total {
		t.Fatalf("listed %d keys, want %d", len(got), total)
	}
	if got[0] != "k0000" || got[len(got)-1] != fmt.Sprintf("k%04d", total-1) {
		t.Fatalf("unexpected bounds: first=%q last=%q", got[0], got[len(got)-1])
	}
}

func TestListFiltersExpiredLargeRefs(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	if err := h.store.Put(ctx, "live", bytes.Repeat([]byte("L"), 1024), store.PutOptions{
		ExpirationTTL: 300 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Put(ctx, "expired", bytes.Repeat([]byte("E"), 1024), store.PutOptions{
		ExpirationTTL: 60 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(120 * time.Second)

	page, err := h.store.List(ctx, store.ListOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Keys) != 1 || page.Keys[0].Name != "live" {
		t.Fatalf("expected only live key, got %+v", page.Keys)
	}
}

func TestPurgeExpiredSkipsRenewedRef(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	if err := h.store.Put(ctx, "k", bytes.Repeat([]byte("R"), 1024), store.PutOptions{
		ExpirationTTL: 60 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(120 * time.Second)

	// Simulate a concurrent renewal right after PurgeExpired scans the expired row.
	renewed := false
	future := h.now.Add(time.Hour)
	if err := h.db.Callback().Query().After("gorm:query").Register("test:renew_after_scan", func(tx *gorm.DB) {
		if renewed || tx.Statement.Table != (Ref{}).TableName() {
			return
		}
		renewed = true
		_ = tx.Session(&gorm.Session{NewDB: true}).Model(&Ref{}).
			Where(clause.Eq{Column: clause.Column{Name: "namespace"}, Value: "testext"}).
			Where(clause.Eq{Column: clause.Column{Name: "key"}, Value: "k"}).
			Update("expires_at", &future).Error
	}); err != nil {
		t.Fatal(err)
	}

	res, err := h.be.PurgeExpired(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsDeleted != 0 || res.FilesDeleted != 0 {
		t.Fatalf("renewed ref must not be purged: %+v", res)
	}
	if _, found, err := h.store.Get(ctx, "k"); err != nil || !found {
		t.Fatalf("renewed value must remain readable: found=%v err=%v", found, err)
	}
}

func TestMySQLSQLQuotesKeyColumn(t *testing.T) {
	db, err := gorm.Open(mysql.New(mysql.Config{
		DSN:                       "user:pass@tcp(localhost:3306)/db",
		SkipInitializeWithVersion: true,
	}), &gorm.Config{
		DryRun:               true,
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	q := db.Model(&Ref{}).
		Where(clause.Eq{Column: clause.Column{Name: "namespace"}, Value: "ns"}).
		Where(clause.Eq{Column: clause.Column{Name: "key"}, Value: "k"}).
		Where(clause.Expr{
			SQL:  "? LIKE ? ESCAPE '\\'",
			Vars: []any{clause.Column{Name: "key"}, "k%"},
		}).
		Where(clause.Gt{Column: clause.Column{Name: "key"}, Value: "a"}).
		Order(clause.OrderByColumn{Column: clause.Column{Name: "key"}, Desc: false}).
		Find(&[]Ref{})
	sql := q.Statement.SQL.String()
	for _, want := range []string{"`key` =", "`key` LIKE", "`key` >", "ORDER BY `key`"} {
		if !strings.Contains(sql, want) {
			t.Fatalf("expected MySQL query to quote key column (%q), got: %s", want, sql)
		}
	}
}

func TestExpiredLargeReadAsMissingAndPurged(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	big := bytes.Repeat([]byte("E"), 2048)
	if err := h.store.Put(ctx, "e", big, store.PutOptions{
		ExpirationTTL: 60 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	ref, _, _ := h.store.getRef(ctx, "e")

	// Not expired yet: purge must leave it alone.
	res, err := h.be.PurgeExpired(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsDeleted != 0 || res.FilesDeleted != 0 {
		t.Fatalf("purge removed a live value: %+v", res)
	}

	// Not yet expired.
	if _, found, _ := h.store.Get(ctx, "e"); !found {
		t.Fatal("should be found before expiry")
	}
	// Advance the clock past expiry.
	h.now = h.now.Add(120 * time.Second)
	if _, found, _ := h.store.Get(ctx, "e"); found {
		t.Fatal("expired value must read as missing")
	}
	// Purge removes file + row.
	res, err = h.be.PurgeExpired(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsDeleted != 1 || res.FilesDeleted != 1 {
		t.Fatalf("purge = %+v", res)
	}
	if _, err := h.be.files.OpenBodyFile("testext", bodyFileNameForRef(ref)); !errors.Is(err, ErrBodyMissing) {
		t.Fatalf("body should be gone after purge, got %v", err)
	}
}

func TestDeleteAndClear(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	if err := h.store.Put(ctx, "small", []byte("x"), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Put(ctx, "big", bytes.Repeat([]byte("B"), 2048), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	bigRef, _, _ := h.store.getRef(ctx, "big")
	if err := h.store.Delete(ctx, "big"); err != nil {
		t.Fatal(err)
	}
	if _, hasRef, _ := h.store.getRef(ctx, "big"); hasRef {
		t.Fatal("ref must be gone after delete")
	}
	if _, err := h.be.files.OpenBodyFile("testext", bodyFileNameForRef(bigRef)); !errors.Is(err, ErrBodyMissing) {
		t.Fatalf("body must be gone after delete, got %v", err)
	}

	if err := h.store.Put(ctx, "big2", bytes.Repeat([]byte("B"), 2048), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if _, hasRef, _ := h.store.getRef(ctx, "big2"); hasRef {
		t.Fatal("ref must be gone after clear")
	}
	if _, ok, _ := h.small.Get(ctx, "small"); ok {
		t.Fatal("small must be gone after clear")
	}
	if files, err := h.be.files.ListFiles("testext"); err != nil || len(files) != 0 {
		t.Fatalf("namespace dir must be empty after clear, files=%+v err=%v", files, err)
	}
}

func TestPutStreamErrorLeavesNoState(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	// A reader that fails mid-stream.
	failing := &errReader{data: bytes.Repeat([]byte("X"), 2048), n: 10, err: errors.New("boom")}
	if err := h.store.PutStream(ctx, "bad", failing, store.PutOptions{}); err == nil {
		t.Fatal("expected failure")
	}
	if _, hasRef, _ := h.store.getRef(ctx, "bad"); hasRef {
		t.Fatal("no ref must remain after failed stream")
	}
	if files, err := h.be.files.ListFiles("testext"); err != nil || len(files) != 0 {
		t.Fatalf("no body or temp file must remain after failed stream, files=%+v err=%v", files, err)
	}
}

// TestPutStreamOverwriteKeepsOldOnFailure: an existing large value must stay
// intact (body + ref) when an overwriting stream aborts mid-write.
func TestPutStreamOverwriteKeepsOldOnFailure(t *testing.T) {
	h := newTestHarness(t, 512)
	ctx := context.Background()
	old := bytes.Repeat([]byte("OLD"), 2048)
	if err := h.store.PutStream(ctx, "k", bytes.NewReader(old), store.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	failing := &errReader{data: bytes.Repeat([]byte("NEW"), 2048), n: 4, err: errors.New("boom")}
	if err := h.store.PutStream(ctx, "k", failing, store.PutOptions{}); err == nil {
		t.Fatal("expected failure")
	}
	got, found, _ := h.store.Get(ctx, "k")
	if !found || !bytes.Equal(got.Value, old) {
		t.Fatalf("old value must survive failed overwrite, got len=%d found=%v", len(got.Value), found)
	}
}

type errReader struct {
	data []byte
	n    int
	err  error
}

func (r *errReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	step := min(len(p), 4)
	copy(p, r.data[:step])
	r.data = r.data[step:]
	return step, nil
}
