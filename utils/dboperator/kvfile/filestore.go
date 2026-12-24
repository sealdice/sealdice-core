package kvfile

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cespare/xxhash/v2"
)

var (
	// ErrBodyMissing reports that a committed body file does not exist on disk.
	ErrBodyMissing = errors.New("kvfile: body not found")
	// ErrInvalidBodyFileName reports an unsafe or malformed body file name.
	ErrInvalidBodyFileName = errors.New("kvfile: invalid body file name")
	// ErrBodyFileExists reports a body file name collision.
	ErrBodyFileExists = errors.New("kvfile: body file already exists")
)

// DefaultThreshold is the raw-size boundary between database-stored small
// values and file-backed large values. Values at or below this size go to the
// repository database; larger values are stored as files under a per-namespace
// folder and referenced from a pointer row.
const DefaultThreshold int64 = 512 * 1024

// FileStore manages the folder-based body storage for large plugin KV values.
//
// Layout:
//
//	root/<namespace>/<hash>-<rand>.bin  current versions
//	root/<namespace>/<hash>.bin         legacy versions (empty Ref.FileName)
//
// Writes are buffered to a <name>.<rand>.tmp file and committed with an atomic
// rename, so a body is never observable half-written. Every committed version
// gets a unique file name, which lets an overwrite publish the new body before
// switching the pointer row without touching the previous body. Keys are
// addressed by a hash prefix to avoid path traversal via hostile keys.
type FileStore struct {
	root string
}

// StoredFile describes one entry in a namespace directory. It is used by the
// orphan collector.
type StoredFile struct {
	Name    string
	ModTime time.Time
}

// NewFileStore creates a FileStore rooted at root, creating it if needed.
func NewFileStore(root string) (*FileStore, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("kvfile: file store root is required")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("kvfile: create root: %w", err)
	}
	return &FileStore{root: filepath.Clean(root)}, nil
}

// sanitizeNamespace validates a plugin namespace for safe use as a directory
// name and a ref/row scope.
func sanitizeNamespace(ns string) (string, error) {
	ns = strings.TrimSpace(ns)
	if ns == "" || ns == "." || ns == ".." {
		return "", errors.New("kvfile: invalid namespace")
	}
	if strings.ContainsAny(ns, `/\`) || strings.Contains(ns, "\x00") {
		return "", errors.New("kvfile: namespace contains unsafe characters")
	}
	return ns, nil
}

// hashKey derives the stable body file prefix for a key. It mirrors how gormkv
// hashes keys, so both layers address a key the same way.
func hashKey(key string) string {
	return strconv.FormatUint(xxhash.Sum64String(key), 16)
}

func (f *FileStore) bodyPath(ns, fileName string) string {
	return filepath.Join(f.root, ns, fileName)
}

func randomSuffix() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "0"
	}
	return hex.EncodeToString(buf)
}

// newBodyFileName returns a unique committed-name for a key. The hash prefix
// keeps files grouped by key for debugging; the random suffix makes every
// version addressable independently so an overwrite never has to replace the
// previous body in place.
func newBodyFileName(key string) string {
	return hashKey(key) + "-" + randomSuffix() + ".bin"
}

func validateFileName(name string) error {
	if name == "" || name == "." || name == ".." ||
		name != filepath.Base(name) ||
		strings.ContainsAny(name, `:/\`) ||
		strings.Contains(name, "\x00") {
		return fmt.Errorf("%w: %q", ErrInvalidBodyFileName, name)
	}
	return nil
}

func validateBodyFileName(name string) error {
	if err := validateFileName(name); err != nil {
		return err
	}
	if !strings.HasSuffix(name, ".bin") {
		return fmt.Errorf("%w: %q", ErrInvalidBodyFileName, name)
	}
	return nil
}

// PutBody streams body into a temporary file under the namespace and commits
// it atomically (rename) under the legacy stable name. It returns the number of
// bytes written. On any failure the temporary file is removed and no body is
// visible.
func (f *FileStore) PutBody(_ context.Context, ns, key string, body io.Reader) (int64, error) {
	dir := filepath.Join(f.root, ns)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, fmt.Errorf("kvfile: mkdir namespace: %w", err)
	}
	dst := filepath.Join(dir, hashKey(key)+".bin")
	tmp := fmt.Sprintf("%s.%s.tmp", dst, randomSuffix())

	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return 0, fmt.Errorf("kvfile: create temp body: %w", err)
	}
	abort := func() {
		_ = out.Close()
		_ = os.Remove(tmp)
	}

	size, err := io.Copy(out, body)
	if err != nil {
		abort()
		return 0, fmt.Errorf("kvfile: write body: %w", err)
	}
	if err := out.Sync(); err != nil {
		abort()
		return 0, fmt.Errorf("kvfile: sync body: %w", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return 0, fmt.Errorf("kvfile: close body: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return 0, fmt.Errorf("kvfile: commit body: %w", err)
	}
	return size, nil
}

// PutBodyTemp streams body to a unique temporary file and returns its path and
// size WITHOUT committing it as the value's body. Callers must follow up with
// CommitBodyFile (to publish) or DiscardTemp (on failure); the value's previous
// body stays intact until CommitBodyFile runs.
func (f *FileStore) PutBodyTemp(ns string, body io.Reader) (string, int64, error) {
	dir := filepath.Join(f.root, ns)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, fmt.Errorf("kvfile: mkdir namespace: %w", err)
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".pending-%s.tmp", randomSuffix()))
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, fmt.Errorf("kvfile: create temp body: %w", err)
	}
	size, err := io.Copy(out, body)
	if err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return "", 0, fmt.Errorf("kvfile: write body: %w", err)
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return "", 0, fmt.Errorf("kvfile: sync body: %w", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", 0, fmt.Errorf("kvfile: close body: %w", err)
	}
	return tmp, size, nil
}

// CommitBody atomically publishes a temp body under the legacy stable name.
// It is kept for callers that still address bodies by key.
func (f *FileStore) CommitBody(ns, key, temp string) error {
	return f.renameBody(ns, hashKey(key)+".bin", temp)
}

// CommitBodyFile atomically publishes a temp body under a unique committed file
// name. The destination must not exist so a version cannot be silently
// overwritten by a name collision.
func (f *FileStore) CommitBodyFile(ns, fileName, temp string) error {
	if err := validateBodyFileName(fileName); err != nil {
		_ = os.Remove(temp)
		return err
	}
	if _, err := os.Stat(f.bodyPath(ns, fileName)); err == nil {
		_ = os.Remove(temp)
		return fmt.Errorf("%w: %s", ErrBodyFileExists, fileName)
	} else if !os.IsNotExist(err) {
		_ = os.Remove(temp)
		return fmt.Errorf("kvfile: stat body: %w", err)
	}
	return f.renameBody(ns, fileName, temp)
}

func (f *FileStore) renameBody(ns, fileName, temp string) error {
	if err := os.Rename(temp, f.bodyPath(ns, fileName)); err != nil {
		_ = os.Remove(temp)
		return fmt.Errorf("kvfile: commit body: %w", err)
	}
	return nil
}

// DiscardTemp removes an uncommitted temp body. Missing files are not errors.
func (f *FileStore) DiscardTemp(temp string) error {
	err := os.Remove(temp)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// ReadTempBytes reads an uncommitted temp body fully. Used to fold a small
// streamed value back into the database store.
func (f *FileStore) ReadTempBytes(temp string) ([]byte, error) {
	data, err := os.ReadFile(temp)
	if err != nil {
		return nil, fmt.Errorf("kvfile: read temp body: %w", err)
	}
	return data, nil
}

// OpenBody opens the legacy stable body file for a key. Callers must close the
// returned file. A missing body reports ErrBodyMissing.
func (f *FileStore) OpenBody(ns, key string) (*os.File, error) {
	return f.OpenBodyFile(ns, hashKey(key)+".bin")
}

// OpenBodyFile opens a committed body by its recorded file name. Callers must
// close the returned file. A missing body reports ErrBodyMissing.
func (f *FileStore) OpenBodyFile(ns, fileName string) (*os.File, error) {
	if err := validateBodyFileName(fileName); err != nil {
		return nil, err
	}
	file, err := os.Open(f.bodyPath(ns, fileName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrBodyMissing
		}
		return nil, fmt.Errorf("kvfile: open body: %w", err)
	}
	return file, nil
}

// RemoveNamespaceDir removes the namespace body directory (and everything
// under it). A missing directory is not an error.
func (f *FileStore) RemoveNamespaceDir(ns string) error {
	dir := filepath.Join(f.root, ns)
	err := os.RemoveAll(dir)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// DeleteBody removes the legacy stable body for a key. Missing bodies are not
// an error.
func (f *FileStore) DeleteBody(ns, key string) error {
	return f.DeleteBodyFile(ns, hashKey(key)+".bin")
}

// DeleteBodyFile removes a committed body by its recorded file name. Missing
// bodies are not an error.
func (f *FileStore) DeleteBodyFile(ns, fileName string) error {
	if err := validateBodyFileName(fileName); err != nil {
		return err
	}
	return f.DeleteFile(ns, fileName)
}

// DeleteFile removes one entry from a namespace directory. It is also used by
// the orphan collector for temp files.
func (f *FileStore) DeleteFile(ns, fileName string) error {
	if err := validateFileName(fileName); err != nil {
		return err
	}
	err := os.Remove(f.bodyPath(ns, fileName))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// Namespaces returns the namespace directories currently present under the
// store root.
func (f *FileStore) Namespaces() ([]string, error) {
	entries, err := os.ReadDir(f.root)
	if err != nil {
		return nil, fmt.Errorf("kvfile: list root: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// ListFiles returns the regular files in a namespace directory. A missing
// directory yields an empty result.
func (f *FileStore) ListFiles(ns string) ([]StoredFile, error) {
	entries, err := os.ReadDir(filepath.Join(f.root, ns))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("kvfile: list namespace: %w", err)
	}
	files := make([]StoredFile, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return nil, fmt.Errorf("kvfile: stat stored file: %w", infoErr)
		}
		files = append(files, StoredFile{Name: entry.Name(), ModTime: info.ModTime()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return files, nil
}
