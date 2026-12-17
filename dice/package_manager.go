package dice

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/semver/v3"

	"sealdice-core/dice/sealpack"
)

const (
	packageStreamBufferSize           = 32 << 10
	defaultPackageDownloadIdleTimeout = 2 * time.Minute
)

var packageOperations = make(chan struct{}, 1)

var packageHTTPClient = newPackageHTTPClient()

func newPackageHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Transport: transport}
}

// PackageManager 扩展包管理器
type PackageManager struct {
	lock                *sync.RWMutex
	parent              *Dice
	downloadIdleTimeout time.Duration

	// 记录已脱离当前 manifest、但仍需从当前进程运行时清理的内容；进程重启后无需保留。
	detachedReload    packageReloadContentFlags
	detachedReloadGen uint64 // 防止重载结束时清除执行期间新增的范围

	// 已安装的包
	packages map[string]*sealpack.Instance

	// 依赖图: A -> [B, C] 表示 A 依赖 B 和 C
	dependencyGraph map[string][]string

	// 反向依赖图: A -> [B, C] 表示 B 和 C 依赖 A
	reverseDependencyGraph map[string][]string
}

type packageArtifactCandidate struct {
	Manifest   *sealpack.Manifest
	SourcePath string
	Version    *semver.Version
}

type packageCacheCandidate struct {
	Manifest    *sealpack.Manifest
	InstallPath string
	Version     *semver.Version
}

type PackageContentFile struct {
	PackageID   string
	Path        string
	PackagePath string
}

type PackageRefreshResult struct {
	Packages  []*sealpack.Instance `json:"packages"`
	Added     []string             `json:"added"`
	Updated   []string             `json:"updated"`
	CacheOnly []string             `json:"cacheOnly"`
	Removed   []string             `json:"removed"`
}

type PackageUploadPreview struct {
	Manifest        *sealpack.Manifest `json:"manifest"`
	Files           []string           `json:"files"`
	FileCount       int                `json:"fileCount"`
	ContentCounts   map[string]int     `json:"contentCounts"`
	ExistingVersion string             `json:"existingVersion,omitempty"`
	InstallAction   string             `json:"installAction"`
}

// PackageDownloadOptions carries optional store metadata used for early checks.
type PackageDownloadOptions struct {
	Hashes       map[string]string
	ExpectedSize uint64
}

// NewPackageManager 创建包管理器
func NewPackageManager(parent *Dice) *PackageManager {
	pm := &PackageManager{
		lock:                   new(sync.RWMutex),
		parent:                 parent,
		downloadIdleTimeout:    defaultPackageDownloadIdleTimeout,
		packages:               make(map[string]*sealpack.Instance),
		dependencyGraph:        make(map[string][]string),
		reverseDependencyGraph: make(map[string][]string),
	}
	return pm
}

// Init 初始化包管理器，并恢复已安装的包。
func (pm *PackageManager) Init() error {
	if err := pm.cleanupLegacyPackageTempDir(); err != nil && pm.parent != nil && pm.parent.Logger != nil {
		pm.parent.Logger.Warnf("清理旧扩展包临时目录失败: %v", err)
	}
	if err := pm.ensurePackageDirs(); err != nil {
		return err
	}
	if err := pm.cleanupPackageStagingDir(); err != nil && pm.parent != nil && pm.parent.Logger != nil {
		pm.parent.Logger.Warnf("清理遗留扩展包暂存文件失败: %v", err)
	}

	pm.lock.Lock()
	defer pm.lock.Unlock()

	if err := pm.loadState(); err != nil {
		pm.parent.Logger.Warnf("加载扩展包状态失败: %v", err)
	}

	if _, err := pm.refreshFromDiskLocked(false); err != nil {
		return err
	}

	return nil
}

func (pm *PackageManager) ensurePackageDirs() error {
	if err := os.MkdirAll(pm.getSourcePackagesPath(), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(pm.getCachePackagesPath(), 0o755); err != nil {
		return err
	}
	return os.MkdirAll(pm.getPackageStagingDir(), 0o755)
}

func (pm *PackageManager) RefreshFromDisk() (*PackageRefreshResult, error) {
	if err := pm.ensurePackageDirs(); err != nil {
		return nil, err
	}

	pm.lock.Lock()
	defer pm.lock.Unlock()
	return pm.refreshFromDiskLocked(true)
}

func (pm *PackageManager) refreshFromDiskLocked(markPendingReload bool) (*PackageRefreshResult, error) {
	candidates, err := pm.scanSourceArtifacts()
	if err != nil {
		return nil, err
	}
	cacheCandidates := pm.scanCacheArtifacts()

	persisted := pm.packages
	loaded := make(map[string]*sealpack.Instance, len(persisted)+len(candidates)+len(cacheCandidates))
	result := &PackageRefreshResult{}

	for pkgID, pkg := range persisted {
		candidate := findCandidateBySourcePath(candidates[pkgID], pkg.SourcePath)
		highestCandidate := pickHighestCandidate(candidates[pkgID])
		if highestCandidate != nil && (candidate == nil || highestCandidate.Version.GreaterThan(candidate.Version)) {
			candidate = highestCandidate
			pm.parent.Logger.Warnf("扩展包 %s 的源文件已变更，将使用最新可用版本 %s", pkgID, candidate.Manifest.Package.Version)
		}
		if candidate != nil {
			wasStale := !pm.installCacheMatchesCandidate(candidate, pm.getPackageInstallPath(pkgID))
			instance, err := pm.materializeCandidate(candidate, pkg)
			if err != nil {
				pm.parent.Logger.Warnf("恢复扩展包 %s 失败: %v", pkgID, err)
			} else {
				changed := packageSourceChanged(pkg, instance) || wasStale
				if markPendingReload && changed {
					pm.retainDetachedReloadScopeLocked(pkg)
					if packageNeedsRefreshPendingReload(pkg, instance, wasStale) {
						pm.addPendingReloadHints(instance, pm.generateReloadHints(instance.Manifest).ReloadHints)
					}
				}
				if changed {
					result.Updated = append(result.Updated, pkgID)
				}
				loaded[pkgID] = instance
				delete(candidates, pkgID)
				delete(cacheCandidates, pkgID)
				continue
			}
		}

		if cacheCandidate := cacheCandidates[pkgID]; cacheCandidate != nil {
			instance, err := pm.materializeCacheCandidate(cacheCandidate, pkg)
			if err != nil {
				pm.parent.Logger.Warnf("从缓存恢复扩展包 %s 失败: %v", pkgID, err)
			} else {
				loaded[pkgID] = instance
				result.CacheOnly = append(result.CacheOnly, pkgID)
				delete(cacheCandidates, pkgID)
				delete(candidates, pkgID)
				continue
			}
		}

		if markPendingReload {
			pm.retainDetachedReloadScopeLocked(pkg)
		}
		pm.parent.Logger.Warnf("扩展包 %s 的源文件和缓存均丢失，已移除记录", pkgID)
		result.Removed = append(result.Removed, pkgID)
	}

	for pkgID, pkgCandidates := range candidates {
		candidate := pickHighestCandidate(pkgCandidates)
		if candidate == nil {
			continue
		}
		instance, err := pm.materializeCandidate(candidate, nil)
		if err != nil {
			pm.parent.Logger.Warnf("初始化新扩展包 %s 失败: %v", pkgID, err)
			continue
		}
		loaded[pkgID] = instance
		result.Added = append(result.Added, pkgID)
		delete(cacheCandidates, pkgID)
	}

	for pkgID, cacheCandidate := range cacheCandidates {
		instance, err := pm.materializeCacheCandidate(cacheCandidate, nil)
		if err != nil {
			pm.parent.Logger.Warnf("初始化缓存扩展包 %s 失败: %v", pkgID, err)
			continue
		}
		loaded[pkgID] = instance
		result.Added = append(result.Added, pkgID)
		result.CacheOnly = append(result.CacheOnly, pkgID)
	}

	pm.packages = loaded
	pm.buildDependencyGraph()
	if err := pm.saveState(); err != nil {
		pm.parent.Logger.Warnf("failed to save package state: %v", err)
	}

	sort.Strings(result.Added)
	sort.Strings(result.Updated)
	sort.Strings(result.CacheOnly)
	sort.Strings(result.Removed)
	result.Packages = sortedPackageInstances(pm.packages)
	return result, nil
}

func (pm *PackageManager) scanSourceArtifacts() (map[string][]*packageArtifactCandidate, error) {
	candidates := make(map[string][]*packageArtifactCandidate)
	sourceRootPath := pm.getSourcePackagesPath()
	sourceRoot, openRootErr := os.OpenRoot(sourceRootPath)
	if openRootErr != nil {
		pm.parent.Logger.Warnf("打开扩展包源目录失败: %v", openRootErr)
		return candidates, nil
	}
	defer sourceRoot.Close()

	err := filepath.WalkDir(sourceRootPath, func(pkgFilePath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			pm.parent.Logger.Warnf("扫描扩展包目录时发生错误: %v", walkErr)
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), "staged-") && strings.HasSuffix(strings.ToLower(d.Name()), ".tmp") {
			relPath, relErr := filepath.Rel(sourceRootPath, pkgFilePath)
			if relErr != nil {
				pm.parent.Logger.Warnf("计算扩展包临时文件相对路径失败 %s: %v", pkgFilePath, relErr)
				return nil
			}
			_ = sourceRoot.Remove(relPath)
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), sealpack.Extension) {
			return nil
		}

		archiveInfo, err := sealpack.InspectArchive(pkgFilePath)
		if err != nil {
			pm.parent.Logger.Warnf("检查扩展包失败 %s: %v", d.Name(), err)
			return nil
		}
		version, err := semver.NewVersion(archiveInfo.Manifest.Package.Version)
		if err != nil {
			pm.parent.Logger.Warnf("解析扩展包版本失败 %s: %v", d.Name(), err)
			return nil
		}
		pkgID := archiveInfo.Manifest.Package.ID
		candidates[pkgID] = append(candidates[pkgID], &packageArtifactCandidate{
			Manifest:   archiveInfo.Manifest,
			SourcePath: pkgFilePath,
			Version:    version,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return candidates, nil
}

func (pm *PackageManager) scanCacheArtifacts() map[string]*packageCacheCandidate {
	candidates := make(map[string]*packageCacheCandidate)
	cacheRootPath := pm.getCachePackagesPath()
	cacheRoot, err := os.OpenRoot(cacheRootPath)
	if err != nil {
		pm.parent.Logger.Warnf("打开扩展包缓存目录失败: %v", err)
		return candidates
	}
	defer cacheRoot.Close()

	err = filepath.WalkDir(cacheRootPath, func(infoPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			pm.parent.Logger.Warnf("扫描扩展包缓存目录时发生错误: %v", walkErr)
			return nil
		}
		if d.IsDir() || d.Name() != sealpack.InfoFile {
			return nil
		}

		relPath, relErr := filepath.Rel(cacheRootPath, infoPath)
		if relErr != nil {
			pm.parent.Logger.Warnf("计算扩展包缓存相对路径失败 %s: %v", infoPath, relErr)
			return nil
		}
		infoFile, openErr := cacheRoot.Open(relPath)
		if openErr != nil {
			pm.parent.Logger.Warnf("读取扩展包缓存 manifest 失败 %s: %v", infoPath, openErr)
			return nil
		}
		data, readErr := io.ReadAll(io.LimitReader(infoFile, sealpack.MaxManifestSize+1))
		_ = infoFile.Close()
		if readErr != nil {
			pm.parent.Logger.Warnf("读取扩展包缓存 manifest 失败 %s: %v", infoPath, readErr)
			return nil
		}
		if int64(len(data)) > sealpack.MaxManifestSize {
			pm.parent.Logger.Warnf("扩展包缓存 manifest 超过 %d MiB: %s", sealpack.MaxManifestSize/(1024*1024), infoPath)
			return nil
		}
		manifest, parseErr := sealpack.ParseManifest(data)
		if parseErr != nil {
			pm.parent.Logger.Warnf("解析扩展包缓存 manifest 失败 %s: %v", infoPath, parseErr)
			return nil
		}
		version, versionErr := semver.NewVersion(manifest.Package.Version)
		if versionErr != nil {
			pm.parent.Logger.Warnf("解析扩展包缓存版本失败 %s: %v", infoPath, versionErr)
			return nil
		}

		pkgID := manifest.Package.ID
		installPath := filepath.Dir(infoPath)
		if !samePackagePath(installPath, pm.getPackageInstallPath(pkgID)) {
			return nil
		}
		candidates[pkgID] = &packageCacheCandidate{
			Manifest:    manifest,
			InstallPath: installPath,
			Version:     version,
		}
		return nil
	})
	if err != nil {
		pm.parent.Logger.Warnf("扫描扩展包缓存目录失败: %v", err)
	}
	return candidates
}

func (pm *PackageManager) materializeCandidate(candidate *packageArtifactCandidate, persisted *sealpack.Instance) (*sealpack.Instance, error) {
	pkgID := candidate.Manifest.Package.ID
	installPath := pm.getPackageInstallPath(pkgID)
	if err := pm.ensureInstallCache(candidate, installPath); err != nil {
		return nil, err
	}

	userDataPath := pm.getUserDataPath(pkgID)
	if err := os.MkdirAll(userDataPath, 0o755); err != nil {
		return nil, err
	}

	config := sealpack.InitDefaultConfig(candidate.Manifest.Config)
	state := sealpack.PackageStateDisabled
	installTime := time.Now()
	var pendingReload []string
	if persisted != nil {
		if persisted.State != "" {
			state = persisted.State
		}
		if !persisted.InstallTime.IsZero() {
			installTime = persisted.InstallTime
		}
		config = sealpack.MergeConfig(config, persisted.Config)
		pendingReload = append([]string(nil), persisted.PendingReload...)
	} else if info, err := os.Stat(candidate.SourcePath); err == nil {
		installTime = info.ModTime()
	}

	return &sealpack.Instance{
		Manifest:      candidate.Manifest,
		State:         state,
		InstallTime:   installTime,
		InstallPath:   installPath,
		SourcePath:    candidate.SourcePath,
		UserDataPath:  userDataPath,
		Config:        config,
		SourceStatus:  sealpack.PackageSourceStatusPresent,
		Files:         pm.listPackageFiles(installPath),
		PendingReload: pendingReload,
	}, nil
}

func (pm *PackageManager) materializeCacheCandidate(candidate *packageCacheCandidate, persisted *sealpack.Instance) (*sealpack.Instance, error) {
	pkgID := candidate.Manifest.Package.ID
	userDataPath := pm.getUserDataPath(pkgID)
	if err := os.MkdirAll(userDataPath, 0o755); err != nil {
		return nil, err
	}

	config := sealpack.InitDefaultConfig(candidate.Manifest.Config)
	state := sealpack.PackageStateInstalled
	installTime := time.Now()
	sourcePath := ""
	var pendingReload []string
	if persisted != nil {
		if persisted.State != "" {
			state = persisted.State
		}
		if !persisted.InstallTime.IsZero() {
			installTime = persisted.InstallTime
		}
		sourcePath = persisted.SourcePath
		config = sealpack.MergeConfig(config, persisted.Config)
		pendingReload = append([]string(nil), persisted.PendingReload...)
	} else if info, err := os.Stat(candidate.InstallPath); err == nil {
		installTime = info.ModTime()
	}

	return &sealpack.Instance{
		Manifest:      candidate.Manifest,
		State:         state,
		InstallTime:   installTime,
		InstallPath:   candidate.InstallPath,
		SourcePath:    sourcePath,
		UserDataPath:  userDataPath,
		Config:        config,
		SourceStatus:  sealpack.PackageSourceStatusCacheOnly,
		SourceWarning: packageCacheOnlyWarning(sourcePath),
		Files:         pm.listPackageFiles(candidate.InstallPath),
		PendingReload: pendingReload,
	}, nil
}

func (pm *PackageManager) listPackageFiles(installPath string) []string {
	files := make([]string, 0)
	if installPath == "" {
		return files
	}
	if err := filepath.WalkDir(installPath, func(currentPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		relPath, err := filepath.Rel(installPath, currentPath)
		if err != nil {
			return err
		}
		packagePath := filepath.ToSlash(relPath)
		if err := sealpack.ValidateRelativePackagePath(packagePath); err != nil {
			return nil //nolint:nilerr // Skip paths that cannot be represented safely in a package.
		}
		files = append(files, packagePath)
		return nil
	}); err != nil && pm.parent != nil && pm.parent.Logger != nil {
		pm.parent.Logger.Warnf("扫描扩展包文件清单失败 %s: %v", installPath, err)
	}
	sort.Strings(files)
	return files
}

func (pm *PackageManager) ensureInstallCache(candidate *packageArtifactCandidate, installPath string) error {
	if pm.installCacheMatchesCandidate(candidate, installPath) {
		return nil
	}

	stagedDir, err := pm.stageExtractPackage(candidate.SourcePath, candidate.Manifest.Package.ID)
	if err != nil {
		return err
	}
	return pm.swapInstallDir(stagedDir, installPath)
}

func (pm *PackageManager) installCacheMatchesCandidate(candidate *packageArtifactCandidate, installPath string) bool {
	infoPath := filepath.Join(installPath, sealpack.InfoFile)
	info, statErr := os.Stat(infoPath)
	if statErr != nil {
		return false
	}
	manifest, parseErr := sealpack.ParseManifestFile(infoPath)
	if parseErr != nil || manifest.Package.ID != candidate.Manifest.Package.ID || manifest.Package.Version != candidate.Manifest.Package.Version {
		return false
	}
	sourceInfo, sourceErr := os.Stat(candidate.SourcePath)
	if sourceErr == nil && sourceInfo.ModTime().After(info.ModTime()) {
		return false
	}
	return true
}

func (pm *PackageManager) stageExtractPackage(pkgPath, pkgID string) (string, error) {
	archiveInfo, err := sealpack.InspectArchive(pkgPath)
	if err != nil {
		return "", err
	}
	return pm.stageExtractPackageContext(context.Background(), pkgPath, pkgID, archiveInfo.UncompressedSize)
}

func (pm *PackageManager) stageExtractPackageContext(ctx context.Context, pkgPath, pkgID string, uncompressedSize uint64) (string, error) {
	if err := pm.checkPackageDiskRequirements(packageDiskRequirement{path: pm.getCachePackagesPath(), bytes: uncompressedSize}); err != nil {
		return "", err
	}
	tempDir, err := os.MkdirTemp(pm.getCachePackagesPath(), strings.ReplaceAll(sealpack.PackageIDToSafePath(pkgID), string(os.PathSeparator), "-")+"-")
	if err != nil {
		return "", err
	}
	diskGuard := newPackageDiskGuard(pm, pm.getCachePackagesPath(), uncompressedSize)
	progress := func(written, _ uint64) error {
		if written < diskGuard.nextCheck && written < uncompressedSize {
			return nil
		}
		chunk := uint64(0)
		if written > diskGuard.written {
			chunk = written - diskGuard.written
		}
		return diskGuard.BeforeWrite(chunk)
	}
	if _, err := sealpack.ExtractArchiveWithProgress(ctx, pkgPath, tempDir, progress); err != nil {
		_ = os.RemoveAll(tempDir)
		return "", err
	}
	return tempDir, nil
}

func (pm *PackageManager) swapInstallDir(stagedDir, finalDir string) error {
	stagedDir = filepath.Clean(stagedDir)
	finalDir = filepath.Clean(finalDir)
	if err := os.MkdirAll(filepath.Dir(finalDir), 0o755); err != nil {
		_ = os.RemoveAll(stagedDir)
		return err
	}

	backupDir := ""
	if _, err := os.Stat(finalDir); err == nil {
		backupDir = finalDir + ".bak-" + time.Now().Format("20060102150405.000000000")
		if err := os.Rename(finalDir, backupDir); err != nil {
			_ = os.RemoveAll(stagedDir)
			return err
		}
	}

	if err := os.Rename(stagedDir, finalDir); err != nil {
		if backupDir != "" {
			_ = os.Rename(backupDir, finalDir)
		}
		_ = os.RemoveAll(stagedDir)
		return err
	}
	if backupDir != "" {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}

func findCandidateBySourcePath(candidates []*packageArtifactCandidate, sourcePath string) *packageArtifactCandidate {
	for _, candidate := range candidates {
		if samePackagePath(candidate.SourcePath, sourcePath) {
			return candidate
		}
	}
	return nil
}

func pickHighestCandidate(candidates []*packageArtifactCandidate) *packageArtifactCandidate {
	var best *packageArtifactCandidate
	for _, candidate := range candidates {
		if best == nil || candidate.Version.GreaterThan(best.Version) {
			best = candidate
		}
	}
	return best
}

func samePackagePath(left, right string) bool {
	if left == "" || right == "" {
		return false
	}
	left = filepath.Clean(left)
	right = filepath.Clean(right)
	if os.PathSeparator == '\\' {
		return strings.EqualFold(left, right)
	}
	return left == right
}

func packageCacheOnlyWarning(sourcePath string) string {
	if sourcePath == "" {
		return "源 .sealpack 文件缺失，当前仅保留 cache/packages 中的安装缓存。请将 sealpack 放回 data/packages 后刷新，或卸载该扩展包。"
	}
	return "源 .sealpack 文件不存在: " + sourcePath + "；当前仅保留 cache/packages 中的安装缓存。请将 sealpack 放回 data/packages 后刷新，或卸载该扩展包。"
}

func packageSourceChanged(previous, next *sealpack.Instance) bool {
	if previous == nil || next == nil {
		return false
	}
	if packageVersionOf(previous) != packageVersionOf(next) {
		return true
	}
	if !samePackagePath(previous.SourcePath, next.SourcePath) {
		return true
	}
	return previous.SourceStatus != next.SourceStatus
}

func packageNeedsRefreshPendingReload(previous, next *sealpack.Instance, cacheStale bool) bool {
	if next == nil || next.State != sealpack.PackageStateEnabled {
		return false
	}
	return cacheStale || packageSourceChanged(previous, next)
}

func (pm *PackageManager) addPendingReloadHints(pkg *sealpack.Instance, hints []string) {
	if pkg == nil || len(hints) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(pkg.PendingReload)+len(hints))
	merged := make([]string, 0, len(pkg.PendingReload)+len(hints))
	for _, hint := range pkg.PendingReload {
		if _, exists := seen[hint]; exists {
			continue
		}
		seen[hint] = struct{}{}
		merged = append(merged, hint)
	}
	for _, hint := range hints {
		if _, exists := seen[hint]; exists {
			continue
		}
		seen[hint] = struct{}{}
		merged = append(merged, hint)
	}
	pkg.PendingReload = merged
}

// getSourcePackagesPath 获取 .sealpack 源文件存放目录
// 路径: data/packages/
func (pm *PackageManager) getSourcePackagesPath() string {
	return filepath.Join(".", "data", sealpack.PackagesDir)
}

// getUserDataPath 获取包的用户数据目录
// 路径: data/extensions/<author>/<package>/_userdata/
func (pm *PackageManager) getUserDataPath(pkgID string) string {
	return filepath.Join(".", "data", "extensions", sealpack.PackageIDToSafePath(pkgID), sealpack.UserDataDir)
}

// getCachePackagesPath 获取解压后的包缓存目录
// 路径: cache/packages/
func (pm *PackageManager) getCachePackagesPath() string {
	return filepath.Join(".", "cache", sealpack.PackagesDir)
}

// getStatePath 获取状态文件路径
func (pm *PackageManager) getStatePath() string {
	return filepath.Join(pm.getSourcePackagesPath(), sealpack.StateFile)
}

func (pm *PackageManager) getPackageSourceDir(pkgID string) string {
	author, _, err := sealpack.ParsePackageID(pkgID)
	if err != nil {
		return pm.getSourcePackagesPath()
	}
	return filepath.Join(pm.getSourcePackagesPath(), author)
}

func (pm *PackageManager) getPackageSourcePath(pkgID, version string) string {
	return filepath.Join(pm.getPackageSourceDir(pkgID), sealpack.PackageSourceFileName(pkgID, version))
}

func (pm *PackageManager) getPackageInstallPath(pkgID string) string {
	return filepath.Join(pm.getCachePackagesPath(), sealpack.PackageIDToSafePath(pkgID))
}

func (pm *PackageManager) removeEmptyParents(path string, stop string) {
	current := filepath.Clean(path)
	stop = filepath.Clean(stop)
	for current != stop && current != "." {
		if err := os.Remove(current); err != nil {
			break
		}
		current = filepath.Dir(current)
	}
}

// loadState 加载持久化状态
func (pm *PackageManager) loadState() error {
	statePath := pm.getStatePath()
	data, err := os.ReadFile(statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	var state sealpack.Persistence
	if err := json.Unmarshal(data, &state); err != nil {
		return err
	}

	for id, persist := range state.Packages {
		// 兼容旧数据：如果没有 UserDataPath，自动计算
		userDataPath := persist.UserDataPath
		if userDataPath == "" {
			userDataPath = pm.getUserDataPath(id)
		}

		pm.packages[id] = &sealpack.Instance{
			State:         persist.State,
			InstallTime:   persist.InstallTime,
			InstallPath:   persist.InstallPath,
			SourcePath:    persist.SourcePath,
			UserDataPath:  userDataPath,
			Config:        persist.Config,
			PendingReload: append([]string(nil), persist.PendingReload...),
		}
		if pm.packages[id].Config == nil {
			pm.packages[id].Config = make(map[string]interface{})
		}
	}

	return nil
}

// saveState 保存持久化状态
func (pm *PackageManager) saveState() error {
	state := sealpack.Persistence{
		Packages: make(map[string]*sealpack.InstancePersist),
	}

	for id, pkg := range pm.packages {
		state.Packages[id] = &sealpack.InstancePersist{
			Version:       packageVersionOf(pkg),
			State:         pkg.State,
			InstallTime:   pkg.InstallTime,
			InstallPath:   pkg.InstallPath,
			SourcePath:    pkg.SourcePath,
			UserDataPath:  pkg.UserDataPath,
			Config:        pkg.Config,
			PendingReload: append([]string(nil), pkg.PendingReload...),
		}
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}

	return writePackageStateFileAtomic(pm.getStatePath(), data)
}

func writePackageStateFileAtomic(statePath string, data []byte) error {
	dir := filepath.Dir(statePath)
	staged, err := os.CreateTemp(dir, "."+filepath.Base(statePath)+".tmp-*")
	if err != nil {
		return err
	}
	stagedPath := staged.Name()
	keepStaged := false
	defer func() {
		_ = staged.Close()
		if !keepStaged {
			_ = os.Remove(stagedPath)
		}
	}()

	if _, err = staged.Write(data); err != nil {
		return err
	}
	if err = staged.Sync(); err != nil {
		return err
	}
	if err = staged.Close(); err != nil {
		return err
	}

	if _, statErr := os.Stat(statePath); errors.Is(statErr, os.ErrNotExist) {
		if err = os.Rename(stagedPath, statePath); err != nil {
			return err
		}
		keepStaged = true
		return nil
	} else if statErr != nil {
		return statErr
	}

	backup, err := os.CreateTemp(dir, "."+filepath.Base(statePath)+".backup-*")
	if err != nil {
		return err
	}
	backupPath := backup.Name()
	if err = backup.Close(); err != nil {
		_ = os.Remove(backupPath)
		return err
	}
	if err = os.Remove(backupPath); err != nil {
		return err
	}
	if err = os.Rename(statePath, backupPath); err != nil {
		return err
	}
	if err = os.Rename(stagedPath, statePath); err != nil {
		if rollbackErr := os.Rename(backupPath, statePath); rollbackErr != nil {
			return errors.Join(
				fmt.Errorf("替换扩展包状态文件失败: %w", err),
				fmt.Errorf("回滚扩展包状态文件失败: %w", rollbackErr),
			)
		}
		return err
	}
	_ = os.Remove(backupPath)
	keepStaged = true
	return nil
}

func loadPackageConfigFromUserData(userDataPath string) (map[string]interface{}, error) {
	if userDataPath == "" {
		return map[string]interface{}{}, nil
	}

	configPath := filepath.Join(userDataPath, sealpack.ConfigFile)
	data, err := os.ReadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]interface{}{}, nil
		}
		return nil, err
	}

	config := map[string]interface{}{}
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, err
	}
	return config, nil
}

// Install 安装扩展包
// 将 .sealpack 复制到 data/packages/，并解压到 cache/packages/
func (pm *PackageManager) Install(pkgPath string) error {
	return pm.InstallContext(context.Background(), pkgPath)
}

// InstallContext installs a managed package source with cancellation support.
func (pm *PackageManager) InstallContext(ctx context.Context, pkgPath string) error {
	validatedPath, err := pm.validateManagedPackageSource(pkgPath)
	if err != nil {
		return err
	}
	return pm.installFromSourceContext(ctx, validatedPath, false)
}

func (pm *PackageManager) installFromSourceContext(ctx context.Context, pkgPath string, sourceAlreadyStaged bool) error {
	pm.lock.Lock()
	defer pm.lock.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	archiveInfo, err := sealpack.InspectArchiveContext(ctx, pkgPath)
	if err != nil {
		return err
	}
	manifest := archiveInfo.Manifest
	pkgID := manifest.Package.ID
	newVersion, err := semver.NewVersion(manifest.Package.Version)
	if err != nil {
		return err
	}

	if checkErr := sealpack.CheckSealVersion(manifest, VERSION.String()); checkErr != nil {
		return checkErr
	}
	if satisfied, missing := pm.CheckDependencies(manifest); !satisfied {
		return &DependencyError{
			PackageID:   pkgID,
			MissingDeps: missing,
		}
	}

	destDir := pm.getPackageSourceDir(pkgID)
	if mkdirErr := os.MkdirAll(destDir, 0o755); mkdirErr != nil {
		return mkdirErr
	}
	destPkgPath := pm.getPackageSourcePath(pkgID, manifest.Package.Version)
	if _, statErr := os.Stat(destPkgPath); statErr == nil {
		return errors.New("the package version is already installed")
	}

	var existing *sealpack.Instance
	if current, exists := pm.packages[pkgID]; exists {
		existing = current
		if current.Manifest != nil {
			existingVersion, parseErr := semver.NewVersion(current.Manifest.Package.Version)
			if parseErr == nil && !newVersion.GreaterThan(existingVersion) {
				return errors.New("the same or a newer package version is already installed")
			}
		}
	}

	stagedSourcePath := pkgPath
	if !sourceAlreadyStaged {
		stagedSourcePath, err = pm.stageSourceArtifact(pkgPath, destDir)
		if err != nil {
			return err
		}
	}
	stagedCachePath, err := pm.stageExtractPackageContext(ctx, pkgPath, pkgID, archiveInfo.UncompressedSize)
	if err != nil {
		if !sourceAlreadyStaged {
			_ = os.Remove(stagedSourcePath)
		}
		return err
	}

	if err := ctx.Err(); err != nil {
		if !sourceAlreadyStaged {
			_ = os.Remove(stagedSourcePath)
		}
		_ = os.RemoveAll(stagedCachePath)
		return err
	}

	// 在移动源文件/切换安装目录前先创建用户数据目录，
	// 失败时不会留下“源文件和安装缓存已就位但包未注册”的半安装状态。
	userDataPath := pm.getUserDataPath(pkgID)
	if err := os.MkdirAll(userDataPath, 0o755); err != nil {
		if !sourceAlreadyStaged {
			_ = os.Remove(stagedSourcePath)
		}
		_ = os.RemoveAll(stagedCachePath)
		return err
	}

	if err := os.Rename(stagedSourcePath, destPkgPath); err != nil {
		if !sourceAlreadyStaged {
			_ = os.Remove(stagedSourcePath)
		}
		_ = os.RemoveAll(stagedCachePath)
		return err
	}
	if err := pm.swapInstallDir(stagedCachePath, pm.getPackageInstallPath(pkgID)); err != nil {
		_ = os.Remove(destPkgPath)
		pm.removeEmptyParents(filepath.Dir(destPkgPath), pm.getSourcePackagesPath())
		return err
	}

	config := sealpack.InitDefaultConfig(manifest.Config)
	state := sealpack.PackageStateDisabled
	pendingReload := []string(nil)
	if existing != nil {
		state = existing.State
		config = sealpack.MergeConfig(config, existing.Config)
		if state == sealpack.PackageStateEnabled {
			pendingReload = append(pendingReload, pm.generateReloadHints(manifest).ReloadHints...)
		}
	} else if persistedConfig, readErr := loadPackageConfigFromUserData(userDataPath); readErr == nil {
		config = sealpack.MergeConfig(config, persistedConfig)
	} else if pm.parent != nil && pm.parent.Logger != nil {
		pm.parent.Logger.Warnf("读取扩展包 %s 用户配置失败: %v", pkgID, readErr)
	}

	if existing != nil {
		pm.retainDetachedReloadScopeLocked(existing)
	}
	pm.packages[pkgID] = &sealpack.Instance{
		Manifest:      manifest,
		State:         state,
		InstallTime:   time.Now(),
		InstallPath:   pm.getPackageInstallPath(pkgID),
		SourcePath:    destPkgPath,
		UserDataPath:  userDataPath,
		Config:        config,
		SourceStatus:  sealpack.PackageSourceStatusPresent,
		Files:         archiveInfo.Files,
		PendingReload: pendingReload,
	}

	if existing != nil && existing.SourcePath != "" && !samePackagePath(existing.SourcePath, destPkgPath) {
		_ = os.Remove(existing.SourcePath)
		pm.removeEmptyParents(filepath.Dir(existing.SourcePath), pm.getSourcePackagesPath())
	}

	pm.buildDependencyGraph()
	if err := pm.saveState(); err != nil {
		pm.parent.Logger.Warnf("failed to save package state: %v", err)
	}

	pm.parent.Logger.Infof("package %s v%s installed", manifest.Package.Name, manifest.Package.Version)
	return nil
}

func (pm *PackageManager) prepareDownloadedPackageContext(ctx context.Context, url string, options PackageDownloadOptions, targetDir, pattern string) (string, uint64, error) {
	if strings.TrimSpace(url) == "" {
		return "", 0, errors.New("未提供下载链接")
	}
	if _, err := packageSHA256Expectation(options.Hashes); err != nil {
		return "", 0, err
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil { // #nosec G703 -- targetDir is selected from manager-controlled package directories.
		return "", 0, errors.New("创建临时目录失败: " + err.Error())
	}
	if options.ExpectedSize > 0 {
		if err := pm.checkIncomingPackageEstimate(targetDir, options.ExpectedSize); err != nil {
			return "", 0, err
		}
	}
	if pm.parent != nil && pm.parent.Logger != nil {
		pm.parent.Logger.Infof("正在从 URL 下载扩展包: %s", url)
	}

	downloadCtx, cancelDownload := context.WithCancel(ctx)
	defer cancelDownload()
	req, err := http.NewRequestWithContext(downloadCtx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := packageHTTPClient.Do(req) //nolint:gosec
	if err != nil {
		return "", 0, errors.New("下载扩展包失败: " + err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if len(message) == 0 {
			return "", 0, fmt.Errorf("无法获取扩展包内容，状态码: %d", resp.StatusCode)
		}
		return "", 0, fmt.Errorf("无法获取扩展包内容，状态码: %d: %s", resp.StatusCode, strings.TrimSpace(string(message)))
	}

	expectedSize := options.ExpectedSize
	if resp.ContentLength > 0 {
		expectedSize = uint64(resp.ContentLength)
		if diskErr := pm.checkIncomingPackageEstimate(targetDir, expectedSize); diskErr != nil {
			return "", 0, diskErr
		}
	}
	startedAt := time.Now()
	idleTimeout := pm.downloadIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultPackageDownloadIdleTimeout
	}
	idleWatchdog := newPackageIdleWatchdog(cancelDownload, idleTimeout)
	defer idleWatchdog.Stop()
	body := &progressPackageReader{src: resp.Body, progress: idleWatchdog.Progress}
	path, written, err := pm.writePackageStream(downloadCtx, targetDir, pattern, body, expectedSize, options.Hashes)
	if err != nil {
		if idleWatchdog.TimedOut() {
			return "", written, fmt.Errorf("下载扩展包失败: 连续 %s 没有接收到数据", idleTimeout)
		}
		return "", written, errors.New("下载扩展包失败: " + err.Error())
	}
	if unsupported := unsupportedPackageHashAlgorithms(options.Hashes); len(unsupported) > 0 && pm.parent != nil && pm.parent.Logger != nil {
		pm.parent.Logger.Warnf("下载校验目前仅支持 sha256，已忽略以下算法: %s", strings.Join(unsupported, ", "))
	}
	if pm.parent != nil && pm.parent.Logger != nil {
		pm.parent.Logger.Infof("扩展包下载完成: %s, 用时 %s", formatPackageBytes(written), time.Since(startedAt).Round(time.Millisecond))
	}
	return path, written, nil
}

func (pm *PackageManager) checkIncomingPackageEstimate(targetDir string, compressedSize uint64) error {
	return pm.checkPackageDiskRequirements(
		packageDiskRequirement{path: targetDir, bytes: compressedSize},
		packageDiskRequirement{path: pm.getCachePackagesPath(), bytes: compressedSize},
	)
}

// InstallFromStream streams an uploaded .sealpack into managed staging, then installs it.
func (pm *PackageManager) InstallFromStream(src io.Reader) error {
	return pm.InstallFromStreamContext(context.Background(), src)
}

// InstallFromStreamContext is the cancellable form of InstallFromStream.
func (pm *PackageManager) InstallFromStreamContext(ctx context.Context, src io.Reader) error {
	if src == nil {
		return errors.New("未提供上传内容")
	}
	release, err := acquirePackageOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	if dirErr := pm.ensurePackageDirs(); dirErr != nil {
		return dirErr
	}
	stagedPath, _, err := pm.writePackageStream(ctx, pm.getPackageStagingDir(), "package_upload_*.part", src, 0, nil)
	if err != nil {
		return errors.New("保存上传文件失败: " + err.Error())
	}
	defer os.Remove(stagedPath)
	return pm.installFromSourceContext(ctx, stagedPath, true)
}

// PreviewFromStreamContext streams an uploaded .sealpack into a temporary file, then inspects it.
func (pm *PackageManager) PreviewFromStreamContext(ctx context.Context, src io.Reader) (*PackageUploadPreview, error) {
	if src == nil {
		return nil, errors.New("未提供上传内容")
	}
	release, err := acquirePackageOperation(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	tmpDir := pm.getPackageTempDir()
	path, _, err := pm.writePackageStream(ctx, tmpDir, "package_preview_*.sealpack", src, 0, nil)
	if err != nil {
		return nil, errors.New("保存上传文件失败: " + err.Error())
	}
	defer os.Remove(path)
	return pm.previewFromSourceContext(ctx, path)
}

func (pm *PackageManager) previewFromSourceContext(ctx context.Context, pkgPath string) (*PackageUploadPreview, error) {
	archiveInfo, err := sealpack.InspectArchiveContext(ctx, pkgPath)
	if err != nil {
		return nil, err
	}
	manifest := archiveInfo.Manifest
	if err := sealpack.CheckSealVersion(manifest, VERSION.String()); err != nil {
		return nil, err
	}

	contentCounts := packageUploadContentCounts(archiveInfo.Files)
	preview := &PackageUploadPreview{
		Manifest:      manifest,
		Files:         archiveInfo.Files,
		FileCount:     len(archiveInfo.Files),
		ContentCounts: contentCounts,
		InstallAction: "install",
	}

	pm.lock.RLock()
	defer pm.lock.RUnlock()
	if existing, ok := pm.packages[manifest.Package.ID]; ok && existing != nil && existing.Manifest != nil {
		preview.ExistingVersion = existing.Manifest.Package.Version
		preview.InstallAction = "upgrade"
	}

	return preview, nil
}

func packageUploadContentCounts(files []string) map[string]int {
	counts := map[string]int{
		"scripts":   0,
		"decks":     0,
		"reply":     0,
		"helpdoc":   0,
		"templates": 0,
		"assets":    0,
	}
	for _, file := range files {
		root := file
		if idx := strings.IndexByte(file, '/'); idx >= 0 {
			root = file[:idx]
		}
		if _, ok := counts[root]; ok {
			counts[root]++
		}
	}
	return counts
}

func copyPackageArchive(dst io.Writer, src io.Reader) (int64, error) {
	return io.CopyBuffer(dst, src, make([]byte, packageStreamBufferSize))
}

type contextPackageReader struct {
	ctx context.Context
	src io.Reader
}

type progressPackageReader struct {
	src      io.Reader
	progress func()
}

func (r *progressPackageReader) Read(data []byte) (int, error) {
	n, err := r.src.Read(data)
	if n > 0 {
		r.progress()
	}
	return n, err
}

type packageIdleWatchdog struct {
	progress chan struct{}
	stop     chan struct{}
	timedOut chan struct{}
	stopOnce sync.Once
}

func newPackageIdleWatchdog(cancel context.CancelFunc, timeout time.Duration) *packageIdleWatchdog {
	watchdog := &packageIdleWatchdog{
		progress: make(chan struct{}, 1),
		stop:     make(chan struct{}),
		timedOut: make(chan struct{}),
	}
	go func() {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for {
			select {
			case <-watchdog.progress:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(timeout)
			case <-timer.C:
				close(watchdog.timedOut)
				cancel()
				return
			case <-watchdog.stop:
				return
			}
		}
	}()
	return watchdog
}

func (w *packageIdleWatchdog) Progress() {
	select {
	case w.progress <- struct{}{}:
	default:
	}
}

func (w *packageIdleWatchdog) Stop() {
	w.stopOnce.Do(func() { close(w.stop) })
}

func (w *packageIdleWatchdog) TimedOut() bool {
	select {
	case <-w.timedOut:
		return true
	default:
		return false
	}
}

func (r *contextPackageReader) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(data)
}

type guardedPackageWriter struct {
	dst   io.Writer
	guard *packageDiskGuard
}

func (w *guardedPackageWriter) Write(data []byte) (int, error) {
	if err := w.guard.BeforeWrite(uint64(len(data))); err != nil {
		return 0, err
	}
	return w.dst.Write(data)
}

func (pm *PackageManager) writePackageStream(ctx context.Context, targetDir, pattern string, src io.Reader, expectedSize uint64, hashes map[string]string) (string, uint64, error) {
	if err := os.MkdirAll(targetDir, 0o755); err != nil { // #nosec G703 -- targetDir is selected from manager-controlled package directories.
		return "", 0, err
	}
	expectedSHA256, err := packageSHA256Expectation(hashes)
	if err != nil {
		return "", 0, err
	}

	file, err := os.CreateTemp(targetDir, pattern)
	if err != nil {
		return "", 0, err
	}
	path := file.Name()
	keep := false
	defer func() {
		_ = file.Close()
		if !keep {
			_ = os.Remove(path)
		}
	}()

	var destination io.Writer = file
	hasher := sha256.New()
	if expectedSHA256 != "" {
		destination = io.MultiWriter(file, hasher)
	}
	guard := newPackageDiskGuard(pm, targetDir, expectedSize)
	written, err := copyPackageArchive(
		&guardedPackageWriter{dst: destination, guard: guard},
		&contextPackageReader{ctx: ctx, src: src},
	)
	if err != nil {
		return "", uint64(max(written, 0)), err
	}
	if written == 0 {
		return "", 0, errors.New("扩展包文件为空")
	}
	if err := file.Close(); err != nil {
		return "", uint64(written), err
	}
	if expectedSHA256 != "" {
		actual := hex.EncodeToString(hasher.Sum(nil))
		if !strings.EqualFold(actual, expectedSHA256) {
			return "", uint64(written), fmt.Errorf("扩展包 SHA-256 校验失败，期望 %s，实际 %s", strings.ToLower(expectedSHA256), actual)
		}
	}
	keep = true
	return path, uint64(written), nil
}

func packageSHA256Expectation(hashes map[string]string) (string, error) {
	if len(hashes) == 0 {
		return "", nil
	}
	for algorithm, expected := range hashes {
		if !strings.EqualFold(algorithm, "sha256") {
			continue
		}
		expected = strings.TrimSpace(expected)
		if expected == "" {
			return "", errors.New("download.hash.sha256 不能为空")
		}
		return expected, nil
	}
	return "", errors.New("下载校验不支持提供的哈希算法，仅支持 sha256")
}

func (pm *PackageManager) getPackageTempDir() string {
	if pm != nil && pm.parent != nil && pm.parent.BaseConfig.Name != "" {
		return filepath.Join(".", "cache", "temp", pm.parent.BaseConfig.Name)
	}
	baseDir := "."
	if pm != nil && pm.parent != nil && pm.parent.BaseConfig.DataDir != "" {
		baseDir = pm.parent.BaseConfig.DataDir
	}
	return filepath.Join(baseDir, "temp")
}

func (pm *PackageManager) getPackageStagingDir() string {
	return filepath.Join(pm.getSourcePackagesPath(), ".staging")
}

func (pm *PackageManager) cleanupPackageStagingDir() error {
	stagingDir := pm.getPackageStagingDir()
	if err := os.RemoveAll(stagingDir); err != nil {
		return err
	}
	return os.MkdirAll(stagingDir, 0o755)
}

func (pm *PackageManager) cleanupLegacyPackageTempDir() error {
	if pm == nil || pm.parent == nil || pm.parent.BaseConfig.Name == "" || pm.parent.BaseConfig.DataDir == "" {
		return nil
	}
	legacyDir := filepath.Join(pm.parent.BaseConfig.DataDir, "temp")
	newDir := pm.getPackageTempDir()
	legacyAbs, err := filepath.Abs(legacyDir)
	if err != nil {
		return err
	}
	newAbs, err := filepath.Abs(newDir)
	if err != nil {
		return err
	}
	if legacyAbs == newAbs {
		return nil
	}
	return os.RemoveAll(legacyAbs)
}

func (pm *PackageManager) validateManagedPackageSource(pkgPath string) (string, error) {
	if strings.TrimSpace(pkgPath) == "" {
		return "", errors.New("扩展包路径不能为空")
	}
	if !strings.EqualFold(filepath.Ext(pkgPath), sealpack.Extension) {
		return "", fmt.Errorf("扩展包文件必须是 %s 文件", sealpack.Extension)
	}

	absSource, err := filepath.Abs(pkgPath)
	if err != nil {
		return "", fmt.Errorf("获取扩展包源文件绝对路径失败: %w", err)
	}
	absTempDir, err := filepath.Abs(pm.getPackageTempDir())
	if err != nil {
		return "", fmt.Errorf("获取扩展包临时目录绝对路径失败: %w", err)
	}
	if mkdirErr := os.MkdirAll(absTempDir, 0o755); mkdirErr != nil {
		return "", fmt.Errorf("创建扩展包临时目录失败: %w", mkdirErr)
	}

	info, err := os.Lstat(absSource)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("扩展包源文件不能是符号链接")
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("扩展包源文件必须是普通文件")
	}

	resolvedTempDir, err := filepath.EvalSymlinks(absTempDir)
	if err != nil {
		return "", fmt.Errorf("解析扩展包临时目录失败: %w", err)
	}
	resolvedSource, err := filepath.EvalSymlinks(absSource)
	if err != nil {
		return "", fmt.Errorf("解析扩展包源文件失败: %w", err)
	}

	rel, err := filepath.Rel(resolvedTempDir, resolvedSource)
	if err != nil || rel == "." || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("扩展包源文件必须位于临时安装目录: %s", pm.getPackageTempDir())
	}
	return resolvedSource, nil
}

func (pm *PackageManager) stageSourceArtifact(srcPath, destDir string) (string, error) {
	// 不用 .sealpack 后缀，避免崩溃残留被 scanSourceArtifacts 当成正式源包。
	tempFile, err := os.CreateTemp(destDir, "staged-*.tmp")
	if err != nil {
		return "", err
	}
	tempPath := tempFile.Name()
	if err := tempFile.Close(); err != nil {
		_ = os.Remove(tempPath) // #nosec G703 -- tempPath is returned by os.CreateTemp.
		return "", err
	}
	if err := pm.copyFile(srcPath, tempPath); err != nil {
		_ = os.Remove(tempPath) // #nosec G703 -- tempPath is returned by os.CreateTemp.
		return "", errors.New("failed to copy extension package: " + err.Error())
	}
	return tempPath, nil
}

func packageVersionOf(pkg *sealpack.Instance) string {
	if pkg == nil || pkg.Manifest == nil {
		return ""
	}
	return pkg.Manifest.Package.Version
}

// Uninstall 卸载扩展包
func (pm *PackageManager) Uninstall(pkgID string, mode sealpack.UninstallMode) error {
	pm.lock.Lock()
	defer pm.lock.Unlock()

	pkg, exists := pm.packages[pkgID]
	if !exists {
		return errors.New("扩展包不存在: " + pkgID)
	}

	// 检查反向依赖
	if deps := pm.reverseDependencyGraph[pkgID]; len(deps) > 0 {
		enabledDeps := make([]string, 0)
		for _, depID := range deps {
			if depPkg, ok := pm.packages[depID]; ok && depPkg.State == sealpack.PackageStateEnabled {
				enabledDeps = append(enabledDeps, depID)
			}
		}
		if len(enabledDeps) > 0 {
			return errors.New("以下扩展包依赖此包: " + strings.Join(enabledDeps, ", "))
		}
	}

	if pkg.State == sealpack.PackageStateEnabled {
		if _, err := pm.disableInternal(pkgID); err != nil {
			return err
		}
	}

	switch mode {
	case sealpack.UninstallModeFull:
		if err := os.RemoveAll(pkg.InstallPath); err != nil {
			return err
		}
		pm.removeEmptyParents(filepath.Dir(pkg.InstallPath), pm.getCachePackagesPath())
		if pkg.SourcePath != "" {
			_ = os.Remove(pkg.SourcePath)
			pm.removeEmptyParents(filepath.Dir(pkg.SourcePath), pm.getSourcePackagesPath())
		}
		if pkg.UserDataPath != "" {
			if err := os.RemoveAll(pkg.UserDataPath); err != nil {
				return err
			}
			pm.removeEmptyParents(filepath.Dir(pkg.UserDataPath), filepath.Join(".", "data", "extensions"))
		}
		pm.retainDetachedReloadScopeLocked(pkg)
		delete(pm.packages, pkgID)

	case sealpack.UninstallModeKeepData:
		if err := os.RemoveAll(pkg.InstallPath); err != nil {
			return err
		}
		pm.removeEmptyParents(filepath.Dir(pkg.InstallPath), pm.getCachePackagesPath())
		if pkg.SourcePath != "" {
			_ = os.Remove(pkg.SourcePath)
			pm.removeEmptyParents(filepath.Dir(pkg.SourcePath), pm.getSourcePackagesPath())
		}
		pm.retainDetachedReloadScopeLocked(pkg)
		delete(pm.packages, pkgID)

	case sealpack.UninstallModeDisable:
		pkg.State = sealpack.PackageStateDisabled
	}

	pm.buildDependencyGraph()
	if err := pm.saveState(); err != nil {
		return err
	}

	pm.parent.Logger.Infof("扩展包 %s 已卸载 (模式: %s)", pkgID, mode)
	return nil
}

// Enable 启用扩展包
func (pm *PackageManager) Enable(pkgID string) (*sealpack.OperationResult, error) {
	pm.lock.Lock()
	defer pm.lock.Unlock()

	pkg, exists := pm.packages[pkgID]
	if !exists {
		return nil, errors.New("扩展包不存在: " + pkgID)
	}

	if pkg.Manifest == nil {
		return nil, errors.New("扩展包 manifest 缺失，无法启用")
	}

	if pkg.State == sealpack.PackageStateEnabled {
		return &sealpack.OperationResult{
			Success:      true,
			Message:      "扩展包已处于启用状态",
			ReloadNeeded: false,
		}, nil
	}

	if pkg.SourceStatus == sealpack.PackageSourceStatusCacheOnly {
		return nil, errors.New("扩展包源文件缺失，无法启用；请将 sealpack 放回 data/packages 后刷新")
	}

	if satisfied, missing := pm.CheckDependencies(pkg.Manifest); !satisfied {
		return nil, &DependencyError{
			PackageID:   pkgID,
			MissingDeps: missing,
		}
	}

	// 启用依赖的包
	for depID := range pkg.Manifest.Dependencies {
		if depPkg, ok := pm.packages[depID]; ok && depPkg.State != sealpack.PackageStateEnabled {
			if _, err := pm.enableInternal(depID); err != nil {
				return nil, errors.New("启用依赖包 " + depID + " 失败: " + err.Error())
			}
		}
	}

	result, err := pm.enableInternal(pkgID)
	if err != nil {
		return nil, err
	}

	return result, nil
}

// enableInternal 内部启用逻辑
func (pm *PackageManager) enableInternal(pkgID string) (*sealpack.OperationResult, error) {
	pkg := pm.packages[pkgID]
	// 禁用会移除运行时缓存，重新启用时先恢复缓存目录。
	if err := pm.linkPackageResources(pkg); err != nil {
		pkg.ErrText = err.Error()
		if saveErr := pm.saveState(); saveErr != nil {
			pm.parent.Logger.Warnf("failed to save package state: %v", saveErr)
		}
		return nil, err
	}
	pkg.State = sealpack.PackageStateEnabled
	pkg.ErrText = ""

	// 生成重载提示并设置待重载状态
	result := pm.generateReloadHints(pkg.Manifest)
	result.Success = true
	result.Message = "扩展包已启用，需要重载相应资源才能生效"

	// 设置待重载状态，供 UI 查询
	pkg.PendingReload = nil
	if result.ReloadNeeded {
		pkg.PendingReload = result.ReloadHints
	}

	if err := pm.saveState(); err != nil {
		return nil, err
	}
	pm.parent.Logger.Infof("扩展包 %s 已启用", pkgID)

	return result, nil
}

// Disable 禁用扩展包
func (pm *PackageManager) Disable(pkgID string) (*sealpack.OperationResult, error) {
	pm.lock.Lock()
	defer pm.lock.Unlock()

	pkg, exists := pm.packages[pkgID]
	if !exists {
		return nil, errors.New("扩展包不存在: " + pkgID)
	}

	if pkg.State != sealpack.PackageStateEnabled {
		return &sealpack.OperationResult{
			Success:      true,
			Message:      "扩展包已处于禁用状态",
			ReloadNeeded: false,
		}, nil
	}

	// 检查反向依赖
	if deps := pm.reverseDependencyGraph[pkgID]; len(deps) > 0 {
		enabledDeps := make([]string, 0)
		for _, depID := range deps {
			if depPkg, ok := pm.packages[depID]; ok && depPkg.State == sealpack.PackageStateEnabled {
				enabledDeps = append(enabledDeps, depID)
			}
		}
		if len(enabledDeps) > 0 {
			return nil, errors.New("以下已启用的扩展包依赖此包: " + strings.Join(enabledDeps, ", "))
		}
	}

	result, err := pm.disableInternal(pkgID)
	if err != nil {
		return nil, err
	}

	return result, nil
}

// disableInternal 内部禁用逻辑
func (pm *PackageManager) disableInternal(pkgID string) (*sealpack.OperationResult, error) {
	pkg := pm.packages[pkgID]
	pkg.State = sealpack.PackageStateDisabled

	// 移除全局目录中的资源链接
	if err := pm.unlinkPackageResources(pkg); err != nil {
		pm.parent.Logger.Warnf("移除扩展包 %s 的资源链接失败: %v", pkgID, err)
	}

	// 生成重载提示并设置待重载状态
	result := pm.generateReloadHints(pkg.Manifest)
	result.Success = true
	result.Message = "扩展包已禁用，需要重载相应资源才能生效"

	// 设置待重载状态，供 UI 查询
	pkg.PendingReload = nil
	if result.ReloadNeeded {
		pkg.PendingReload = result.ReloadHints
	}

	if err := pm.saveState(); err != nil {
		return nil, err
	}
	pm.parent.Logger.Infof("扩展包 %s 已禁用", pkgID)

	return result, nil
}

// CheckDependencies 检查依赖是否满足
func (pm *PackageManager) CheckDependencies(manifest *sealpack.Manifest) (bool, []string) {
	missing := make([]string, 0)

	for depID, constraint := range manifest.Dependencies {
		depPkg, exists := pm.packages[depID]
		if !exists {
			missing = append(missing, depID)
			continue
		}

		satisfied, err := sealpack.CheckDependencyConstraint(constraint, depPkg.Manifest.Package.Version)
		if err != nil {
			missing = append(missing, depID+" ("+err.Error()+")")
			continue
		}

		if !satisfied {
			missing = append(missing, depID+" (需要 "+constraint+", 已安装 "+depPkg.Manifest.Package.Version+")")
		}
	}

	return len(missing) == 0, missing
}

// buildDependencyGraph 构建依赖图
func (pm *PackageManager) buildDependencyGraph() {
	pm.dependencyGraph = make(map[string][]string)
	pm.reverseDependencyGraph = make(map[string][]string)

	for pkgID, pkg := range pm.packages {
		if pkg.Manifest == nil {
			continue
		}

		deps := make([]string, 0, len(pkg.Manifest.Dependencies))
		for depID := range pkg.Manifest.Dependencies {
			deps = append(deps, depID)

			if pm.reverseDependencyGraph[depID] == nil {
				pm.reverseDependencyGraph[depID] = make([]string, 0)
			}
			pm.reverseDependencyGraph[depID] = append(pm.reverseDependencyGraph[depID], pkgID)
		}
		pm.dependencyGraph[pkgID] = deps
	}
}

// GetConfig 获取包的用户配置
func (pm *PackageManager) GetConfig(pkgID string) (map[string]interface{}, error) {
	pm.lock.RLock()
	defer pm.lock.RUnlock()

	pkg, exists := pm.packages[pkgID]
	if !exists {
		return nil, errors.New("扩展包不存在: " + pkgID)
	}

	return pkg.Config, nil
}

// SetConfig 设置包的用户配置
func (pm *PackageManager) SetConfig(pkgID string, config map[string]interface{}) error {
	pm.lock.Lock()
	defer pm.lock.Unlock()

	pkg, exists := pm.packages[pkgID]
	if !exists {
		return errors.New("扩展包不存在: " + pkgID)
	}

	if pkg.Manifest == nil {
		return errors.New("扩展包 manifest 缺失，无法设置配置")
	}

	// 验证配置
	if err := sealpack.ValidateConfig(config, pkg.Manifest.Config); err != nil {
		return err
	}

	oldConfig := pkg.Config

	// 先持久化配置文件，成功后再更新内存，失败时内存保持旧值。
	if err := os.MkdirAll(pkg.UserDataPath, 0o755); err != nil {
		return err
	}
	configPath := filepath.Join(pkg.UserDataPath, sealpack.ConfigFile)
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(configPath, data, 0644); err != nil {
		return err
	}

	pkg.Config = config
	if err := pm.saveState(); err != nil {
		pkg.Config = oldConfig
		if oldData, marshalErr := json.MarshalIndent(oldConfig, "", "  "); marshalErr == nil {
			_ = os.WriteFile(configPath, oldData, 0644)
		}
		return err
	}
	return nil
}

// List 列出所有已安装的包
func packageInstanceSortKey(pkg *sealpack.Instance) string {
	if pkg == nil {
		return ""
	}
	if pkg.Manifest != nil && pkg.Manifest.Package.ID != "" {
		return pkg.Manifest.Package.ID
	}
	if pkg.SourcePath != "" {
		return filepath.ToSlash(pkg.SourcePath)
	}
	return filepath.ToSlash(pkg.InstallPath)
}

func sortedPackageInstances(packages map[string]*sealpack.Instance) []*sealpack.Instance {
	result := make([]*sealpack.Instance, 0, len(packages))
	for _, pkg := range packages {
		result = append(result, pkg)
	}
	sort.SliceStable(result, func(i, j int) bool {
		return packageInstanceSortKey(result[i]) < packageInstanceSortKey(result[j])
	})
	return result
}

func (pm *PackageManager) List() []*sealpack.Instance {
	pm.lock.RLock()
	defer pm.lock.RUnlock()

	return sortedPackageInstances(pm.packages)
}

// Get 获取指定包
func (pm *PackageManager) Get(pkgID string) (*sealpack.Instance, bool) {
	pm.lock.RLock()
	defer pm.lock.RUnlock()

	pkg, exists := pm.packages[pkgID]
	return pkg, exists
}

// GetEnabled 获取所有已启用的包
func (pm *PackageManager) GetEnabled() []*sealpack.Instance {
	pm.lock.RLock()
	defer pm.lock.RUnlock()

	result := make([]*sealpack.Instance, 0)
	for _, pkg := range pm.packages {
		if pkg.State == sealpack.PackageStateEnabled {
			result = append(result, pkg)
		}
	}
	sort.SliceStable(result, func(i, j int) bool {
		return packageInstanceSortKey(result[i]) < packageInstanceSortKey(result[j])
	})
	return result
}

// GetEnabledContentFiles 获取所有已启用包中某种资源类型的文件列表
func (pm *PackageManager) GetEnabledContentFiles(contentType string) []PackageContentFile {
	pm.lock.RLock()
	defer pm.lock.RUnlock()
	return pm.getEnabledContentFilesLocked(contentType)
}

func (pm *PackageManager) getEnabledContentFilesLocked(contentType string) []PackageContentFile {
	pkgIDs := make([]string, 0, len(pm.packages))
	for pkgID, pkg := range pm.packages {
		if pkg != nil && pkg.State == sealpack.PackageStateEnabled && pkg.Manifest != nil {
			pkgIDs = append(pkgIDs, pkgID)
		}
	}
	sort.Strings(pkgIDs)

	result := make([]PackageContentFile, 0)
	for _, pkgID := range pkgIDs {
		result = append(result, pm.collectPackageContentFiles(pm.packages[pkgID], contentType)...)
	}
	return result
}

func (pm *PackageManager) collectPackageContentFiles(pkg *sealpack.Instance, contentType string) []PackageContentFile {
	patterns := packageContentPatterns(pkg.Manifest, contentType)
	if len(patterns) == 0 {
		return nil
	}

	baseDir := filepath.Join(pkg.InstallPath, contentType)
	if _, err := os.Stat(baseDir); err != nil {
		return nil
	}

	files := make([]PackageContentFile, 0)
	seen := make(map[string]struct{})
	if err := filepath.WalkDir(baseDir, func(currentPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		relPath, err := filepath.Rel(pkg.InstallPath, currentPath)
		if err != nil {
			return err
		}
		packagePath := filepath.ToSlash(relPath)
		if !matchesPackageContentPatterns(patterns, packagePath) {
			return nil
		}
		if _, exists := seen[packagePath]; exists {
			return nil
		}
		seen[packagePath] = struct{}{}
		files = append(files, PackageContentFile{
			PackageID:   pkg.Manifest.Package.ID,
			Path:        currentPath,
			PackagePath: packagePath,
		})
		return nil
	}); err != nil {
		pm.parent.Logger.Warnf("扫描扩展包资源目录失败 %s: %v", baseDir, err)
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].PackagePath < files[j].PackagePath
	})
	return files
}

func packageContentPatterns(manifest *sealpack.Manifest, contentType string) []string {
	if manifest == nil {
		return nil
	}
	switch contentType {
	case "scripts":
		return manifest.Contents.Scripts
	case "decks":
		return manifest.Contents.Decks
	case "reply":
		return manifest.Contents.Reply
	case "helpdoc":
		return manifest.Contents.Helpdoc
	case "templates":
		return manifest.Contents.Templates
	default:
		return nil
	}
}

func matchesPackageContentPatterns(patterns []string, packagePath string) bool {
	for _, pattern := range patterns {
		if matchPackageContentPattern(pattern, packagePath) {
			return true
		}
	}
	return false
}

func matchPackageContentPattern(pattern, packagePath string) bool {
	patternSegments := strings.Split(filepath.ToSlash(pattern), "/")
	pathSegments := strings.Split(filepath.ToSlash(packagePath), "/")
	return matchPackageContentPatternSegments(patternSegments, pathSegments)
}

func matchPackageContentPatternSegments(patternSegments, pathSegments []string) bool {
	if len(patternSegments) == 0 {
		return len(pathSegments) == 0
	}
	if patternSegments[0] == "**" {
		if matchPackageContentPatternSegments(patternSegments[1:], pathSegments) {
			return true
		}
		for idx := range pathSegments {
			if matchPackageContentPatternSegments(patternSegments[1:], pathSegments[idx+1:]) {
				return true
			}
		}
		return false
	}
	if len(pathSegments) == 0 {
		return false
	}
	matched, err := path.Match(patternSegments[0], pathSegments[0])
	if err != nil || !matched {
		return false
	}
	return matchPackageContentPatternSegments(patternSegments[1:], pathSegments[1:])
}

// GetEnabledContentDirs 获取已启用包中包含该资源的目录列表
func (pm *PackageManager) GetEnabledContentDirs(contentType string) []string {
	files := pm.GetEnabledContentFiles(contentType)
	dirSet := make(map[string]struct{}, len(files))
	dirs := make([]string, 0, len(files))
	for _, file := range files {
		dir := filepath.Dir(file.Path)
		if _, exists := dirSet[dir]; exists {
			continue
		}
		dirSet[dir] = struct{}{}
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	return dirs
}

// LoadAllEnabled 加载所有已启用包的资源
func (pm *PackageManager) LoadAllEnabled() {
	pm.lock.RLock()
	defer pm.lock.RUnlock()

	for pkgID, pkg := range pm.packages {
		if pkg.State == sealpack.PackageStateEnabled {
			pm.parent.Logger.Infof("加载扩展包 %s 的资源", pkgID)
			// TODO: 实际的资源加载逻辑
		}
	}
}

// GetSandbox 获取包的沙箱
func (pm *PackageManager) GetSandbox(pkgID string) (*sealpack.Sandbox, error) {
	pm.lock.RLock()
	defer pm.lock.RUnlock()

	pkg, exists := pm.packages[pkgID]
	if !exists {
		return nil, errors.New("扩展包不存在: " + pkgID)
	}

	return sealpack.NewSandboxFromInstance(pkg), nil
}

// generateReloadHints 根据包的内容生成重载提示
func (pm *PackageManager) generateReloadHints(manifest *sealpack.Manifest) *sealpack.OperationResult {
	hints := make([]string, 0)

	if manifest == nil {
		return &sealpack.OperationResult{
			ReloadNeeded: false,
			ReloadHints:  hints,
		}
	}

	// 可重载的资源
	if len(manifest.Contents.Scripts) > 0 {
		hints = append(hints, "JS 脚本 - 可通过重载接口生效")
	}

	if len(manifest.Contents.Decks) > 0 {
		hints = append(hints, "牌堆 - 可通过重载接口生效")
	}

	if len(manifest.Contents.Reply) > 0 {
		hints = append(hints, "自动回复 - 可通过重载接口生效")
	}

	if len(manifest.Contents.Helpdoc) > 0 {
		hints = append(hints, "帮助文档 - 可通过重载接口生效")
	}

	if len(manifest.Contents.Templates) > 0 {
		hints = append(hints, "游戏系统模板 - 可通过重载接口生效")
	}

	return &sealpack.OperationResult{
		ReloadNeeded: len(hints) > 0,
		ReloadHints:  hints,
	}
}

// Reload 按指定扩展包声明的资源类型触发重载。
// 对已禁用的扩展包也允许执行，以便把内存中的旧资源清掉。
func (pm *PackageManager) Reload(pkgID string) (*sealpack.ReloadResult, error) {
	pm.lock.RLock()
	pkg, exists := pm.packages[pkgID]
	detachedReloadGen := pm.detachedReloadGen
	pm.lock.RUnlock()

	if !exists {
		return nil, errors.New("扩展包不存在: " + pkgID)
	}
	manifest := pkg.Manifest
	if manifest == nil {
		return &sealpack.ReloadResult{Success: false, Message: "扩展包 manifest 缺失"}, nil
	}

	exec := pm.reloadPackageContent(packageReloadContentFlagsFromManifest(manifest))
	result := exec.result

	pm.lock.Lock()
	pendingChanged := pm.clearPendingReloadForAllLocked(exec.succeeded)
	pm.clearDetachedReloadScopeLocked(exec.succeeded, detachedReloadGen)
	if pendingChanged {
		if err := pm.saveState(); err != nil {
			pm.parent.Logger.Warnf("failed to save package state: %v", err)
		}
	}
	pm.lock.Unlock()

	pm.parent.Logger.Infof("扩展包 %s 重载完成: %s", pkgID, result.Message)
	return result, nil
}

// ReloadAll 重载所有已启用扩展包的资源，并应用待重载的禁用变更。
// ReloadByContent reloads package resources globally by content type and clears matching pending flags.
func (pm *PackageManager) ReloadByContent(contentType string) (*sealpack.ReloadResult, error) {
	flags, err := packageReloadContentFlagsFromContentType(contentType)
	if err != nil {
		return nil, err
	}
	pm.lock.RLock()
	detachedReloadGen := pm.detachedReloadGen
	pm.lock.RUnlock()

	exec := pm.reloadPackageContent(flags)
	result := exec.result

	pm.lock.Lock()
	pendingChanged := pm.clearPendingReloadForAllLocked(exec.succeeded)
	pm.clearDetachedReloadScopeLocked(exec.succeeded, detachedReloadGen)
	if pendingChanged {
		if err := pm.saveState(); err != nil {
			pm.parent.Logger.Warnf("failed to save package state: %v", err)
		}
	}
	pm.lock.Unlock()

	pm.parent.Logger.Infof("package reload by content finished (%s): %s", strings.TrimSpace(contentType), result.Message)
	return result, nil
}

func (pm *PackageManager) ReloadAll() (*sealpack.ReloadResult, error) {
	pm.lock.RLock()
	flags := pm.detachedReload
	detachedReloadGen := pm.detachedReloadGen
	for _, pkg := range pm.packages {
		if pkg == nil || pkg.Manifest == nil {
			continue
		}
		if pkg.State != sealpack.PackageStateEnabled && len(pkg.PendingReload) == 0 {
			continue
		}
		flags = flags.merge(packageReloadContentFlagsFromManifest(pkg.Manifest))
	}
	pm.lock.RUnlock()

	exec := pm.reloadPackageContent(flags)
	result := exec.result

	pm.lock.Lock()
	pendingChanged := pm.clearPendingReloadForAllLocked(exec.succeeded)
	pm.clearDetachedReloadScopeLocked(exec.succeeded, detachedReloadGen)
	if pendingChanged {
		_ = pm.saveState()
	}
	pm.lock.Unlock()

	pm.parent.Logger.Infof("扩展包全局重载完成: %s", result.Message)
	return result, nil
}

type packageReloadContentFlags struct {
	scripts   bool
	decks     bool
	reply     bool
	helpdoc   bool
	templates bool
}

type packageReloadExecution struct {
	result    *sealpack.ReloadResult
	succeeded packageReloadContentFlags
	failed    packageReloadContentFlags
}

func packageReloadContentFlagsFromManifest(manifest *sealpack.Manifest) packageReloadContentFlags {
	if manifest == nil {
		return packageReloadContentFlags{}
	}
	return packageReloadContentFlags{
		scripts:   len(manifest.Contents.Scripts) > 0,
		decks:     len(manifest.Contents.Decks) > 0,
		reply:     len(manifest.Contents.Reply) > 0,
		helpdoc:   len(manifest.Contents.Helpdoc) > 0,
		templates: len(manifest.Contents.Templates) > 0,
	}
}

func packageReloadContentFlagsFromContentType(contentType string) (packageReloadContentFlags, error) {
	switch strings.TrimSpace(strings.ToLower(contentType)) {
	case "scripts":
		return packageReloadContentFlags{scripts: true}, nil
	case "decks":
		return packageReloadContentFlags{decks: true}, nil
	case "reply":
		return packageReloadContentFlags{reply: true}, nil
	case "helpdoc":
		return packageReloadContentFlags{helpdoc: true}, nil
	case "templates":
		return packageReloadContentFlags{templates: true}, nil
	default:
		return packageReloadContentFlags{}, errors.New("unsupported reload content type: " + contentType)
	}
}

func (flags packageReloadContentFlags) merge(other packageReloadContentFlags) packageReloadContentFlags {
	flags.scripts = flags.scripts || other.scripts
	flags.decks = flags.decks || other.decks
	flags.reply = flags.reply || other.reply
	flags.helpdoc = flags.helpdoc || other.helpdoc
	flags.templates = flags.templates || other.templates
	return flags
}

func (flags packageReloadContentFlags) without(other packageReloadContentFlags) packageReloadContentFlags {
	if other.scripts {
		flags.scripts = false
	}
	if other.decks {
		flags.decks = false
	}
	if other.reply {
		flags.reply = false
	}
	if other.helpdoc {
		flags.helpdoc = false
	}
	if other.templates {
		flags.templates = false
	}
	return flags
}

func packageReloadContentFlagsFromHints(hints []string) packageReloadContentFlags {
	flags := packageReloadContentFlags{}
	for _, hint := range hints {
		flags.scripts = flags.scripts || reloadHintMatchesContentType(hint, "scripts")
		flags.decks = flags.decks || reloadHintMatchesContentType(hint, "decks")
		flags.reply = flags.reply || reloadHintMatchesContentType(hint, "reply")
		flags.helpdoc = flags.helpdoc || reloadHintMatchesContentType(hint, "helpdoc")
		flags.templates = flags.templates || reloadHintMatchesContentType(hint, "templates")
	}
	return flags
}

func packageReloadContentFlagsFromPreviousInstance(pkg *sealpack.Instance) packageReloadContentFlags {
	if pkg == nil {
		return packageReloadContentFlags{}
	}
	if pkg.State == sealpack.PackageStateEnabled {
		return packageReloadContentFlagsFromManifest(pkg.Manifest)
	}
	return packageReloadContentFlagsFromHints(pkg.PendingReload)
}

func (pm *PackageManager) retainDetachedReloadScopeLocked(pkg *sealpack.Instance) {
	flags := packageReloadContentFlagsFromPreviousInstance(pkg)
	if flags.count() == 0 {
		return
	}
	pm.detachedReload = pm.detachedReload.merge(flags)
	pm.detachedReloadGen++
}

func (pm *PackageManager) clearDetachedReloadScopeLocked(succeeded packageReloadContentFlags, generation uint64) {
	if pm.detachedReloadGen != generation {
		return
	}
	pm.detachedReload = pm.detachedReload.without(succeeded)
}

func (flags packageReloadContentFlags) contains(kind string) bool {
	switch kind {
	case "scripts":
		return flags.scripts
	case "decks":
		return flags.decks
	case "reply":
		return flags.reply
	case "helpdoc":
		return flags.helpdoc
	case "templates":
		return flags.templates
	default:
		return false
	}
}

func (flags packageReloadContentFlags) count() int {
	count := 0
	if flags.scripts {
		count++
	}
	if flags.decks {
		count++
	}
	if flags.reply {
		count++
	}
	if flags.helpdoc {
		count++
	}
	if flags.templates {
		count++
	}
	return count
}

func buildReloadResultMessage(successCount, failedCount int, needRestart bool) string {
	switch {
	case successCount == 0 && failedCount == 0 && !needRestart:
		return "没有需要重载的资源"
	case successCount == 0 && failedCount == 0:
		return "需要重启后才能生效"
	case successCount > 0 && failedCount == 0 && needRestart:
		return "资源重载完成，部分内容仍需重启才能生效"
	case successCount > 0 && failedCount == 0:
		return "资源重载完成"
	case successCount == 0 && failedCount > 0 && needRestart:
		return "资源重载失败，部分内容仍需重启才能生效"
	case successCount == 0 && failedCount > 0:
		return "资源重载失败"
	case needRestart:
		return "部分资源重载成功，部分失败，另有内容仍需重启"
	default:
		return "部分资源重载成功，部分失败"
	}
}

func reloadHintMatchesContentType(hint, kind string) bool {
	hint = strings.TrimSpace(hint)
	switch kind {
	case "scripts":
		return hint == "scripts" || strings.HasPrefix(hint, "JS 脚本")
	case "decks":
		return hint == "decks" || strings.HasPrefix(hint, "牌堆")
	case "reply":
		return hint == "reply" || strings.HasPrefix(hint, "自动回复") || strings.HasPrefix(hint, "自定义回复")
	case "helpdoc":
		return hint == "helpdoc" || strings.HasPrefix(hint, "帮助文档")
	case "templates":
		return hint == "templates" || strings.HasPrefix(hint, "游戏系统模板")
	default:
		return false
	}
}

func (pm *PackageManager) clearPendingReloadLocked(pkg *sealpack.Instance, succeeded packageReloadContentFlags) bool {
	if pkg == nil || len(pkg.PendingReload) == 0 {
		return false
	}

	remaining := make([]string, 0, len(pkg.PendingReload))
	changed := false
	for _, hint := range pkg.PendingReload {
		shouldClear := false
		for _, kind := range []string{"scripts", "decks", "reply", "helpdoc", "templates"} {
			if succeeded.contains(kind) && reloadHintMatchesContentType(hint, kind) {
				shouldClear = true
				break
			}
		}
		if shouldClear {
			changed = true
			continue
		}
		remaining = append(remaining, hint)
	}
	if !changed {
		return false
	}
	if len(remaining) == 0 {
		pkg.PendingReload = nil
	} else {
		pkg.PendingReload = remaining
	}
	return true
}

func (pm *PackageManager) clearPendingReloadForAllLocked(succeeded packageReloadContentFlags) bool {
	changed := false
	for _, pkg := range pm.packages {
		if pm.clearPendingReloadLocked(pkg, succeeded) {
			changed = true
		}
	}
	return changed
}

func (pm *PackageManager) reloadPackageContent(flags packageReloadContentFlags) packageReloadExecution {
	result := &sealpack.ReloadResult{
		Success:       true,
		ReloadedItems: make(map[string]string),
		RestartHints:  make([]string, 0),
	}
	exec := packageReloadExecution{result: result}

	if flags.scripts {
		res, reloadErr := pm.parent.JsReloadWithOptions(JsReloadOptions{Trigger: "package", NonBlocking: true})
		switch {
		case reloadErr != nil:
			result.ReloadedItems["scripts"] = "JS 脚本重载失败: " + reloadErr.Error()
			exec.failed.scripts = true
			result.Success = false
		case res.Interrupted:
			result.ReloadedItems["scripts"] = "JS 脚本重载已被手动中断"
			exec.failed.scripts = true
			result.Success = false
		default:
			result.ReloadedItems["scripts"] = "JS 脚本已重载"
			exec.succeeded.scripts = true
		}
	}
	if flags.decks {
		DeckReload(pm.parent)
		result.ReloadedItems["decks"] = "牌堆已重载"
		exec.succeeded.decks = true
	}
	if flags.reply {
		ReplyReload(pm.parent)
		result.ReloadedItems["reply"] = "自定义回复已重载"
		exec.succeeded.reply = true
	}
	if flags.helpdoc {
		if err := pm.reloadHelpdocs(); err != nil {
			result.ReloadedItems["helpdoc"] = "帮助文档重载失败: " + err.Error()
			exec.failed.helpdoc = true
			result.Success = false
		} else {
			result.ReloadedItems["helpdoc"] = "帮助文档已重载"
			exec.succeeded.helpdoc = true
		}
	}
	if flags.templates {
		if err := pm.reloadTemplates(); err != nil {
			result.ReloadedItems["templates"] = "游戏系统模板重载失败: " + err.Error()
			exec.failed.templates = true
			result.Success = false
		} else {
			result.ReloadedItems["templates"] = "游戏系统模板已重载"
			exec.succeeded.templates = true
		}
	}

	result.Message = buildReloadResultMessage(exec.succeeded.count(), exec.failed.count(), result.NeedRestart)
	return exec
}

func (pm *PackageManager) reloadHelpdocs() error {
	if pm.parent == nil || pm.parent.Parent == nil {
		return errors.New("help manager is unavailable")
	}
	return pm.parent.Parent.ReloadHelp()
}

func (pm *PackageManager) reloadTemplates() error {
	templateFiles := pm.GetEnabledContentFiles("templates")
	paths := make([]string, 0, len(templateFiles))
	for _, file := range templateFiles {
		paths = append(paths, file.Path)
	}
	return pm.parent.GameSystemTemplateReloadFiles(paths)
}

// linkPackageResources 恢复扩展包运行时缓存目录。
func (pm *PackageManager) linkPackageResources(pkg *sealpack.Instance) error {
	if pkg == nil || pkg.Manifest == nil {
		return errors.New("扩展包 manifest 缺失")
	}
	if pkg.SourcePath == "" {
		return errors.New("扩展包源文件路径缺失")
	}
	if pkg.InstallPath == "" {
		pkg.InstallPath = pm.getPackageInstallPath(pkg.Manifest.Package.ID)
	}
	return pm.ensureInstallCache(&packageArtifactCandidate{
		Manifest:   pkg.Manifest,
		SourcePath: pkg.SourcePath,
	}, pkg.InstallPath)
}

// unlinkPackageResources 移除运行时缓存目录，等待重载后从内存中清理资源。
func (pm *PackageManager) unlinkPackageResources(pkg *sealpack.Instance) error {
	if pkg == nil || pkg.InstallPath == "" {
		return nil
	}
	if err := os.RemoveAll(pkg.InstallPath); err != nil {
		return err
	}
	pm.removeEmptyParents(filepath.Dir(pkg.InstallPath), pm.getCachePackagesPath())
	return nil
}

// copyFile 复制文件
func (pm *PackageManager) copyFile(src, dst string) error {
	srcFile, err := os.Open(src) // #nosec G703 -- callers validate managed package paths before copying.
	if err != nil {
		return err
	}
	defer srcFile.Close()

	dstFile, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer dstFile.Close()

	if _, err := io.Copy(dstFile, srcFile); err != nil {
		return err
	}

	return dstFile.Sync()
}

func verifyDownloadedPackageHash(data []byte, hashes map[string]string) error {
	expected, err := packageSHA256Expectation(hashes)
	if err != nil || expected == "" {
		return err
	}
	sum := sha256.Sum256(data)
	actual := hex.EncodeToString(sum[:])
	if !strings.EqualFold(actual, expected) {
		return fmt.Errorf("扩展包 SHA-256 校验失败，期望 %s，实际 %s", strings.ToLower(expected), actual)
	}
	return nil
}

func unsupportedPackageHashAlgorithms(hashes map[string]string) []string {
	if len(hashes) == 0 {
		return nil
	}
	result := make([]string, 0, len(hashes))
	for algorithm := range hashes {
		if strings.EqualFold(algorithm, "sha256") {
			continue
		}
		result = append(result, algorithm)
	}
	sort.Strings(result)
	return result
}

// InstallFromURL 从 URL 下载并安装扩展包
func (pm *PackageManager) InstallFromURL(url string, hashes map[string]string) error {
	return pm.InstallFromURLContext(context.Background(), url, hashes)
}

// InstallFromURLContext is the cancellable form of InstallFromURL.
func (pm *PackageManager) InstallFromURLContext(ctx context.Context, url string, hashes map[string]string) error {
	return pm.InstallFromURLWithOptionsContext(ctx, url, PackageDownloadOptions{Hashes: hashes})
}

// InstallFromURLWithOptionsContext downloads directly into managed staging and installs it.
func (pm *PackageManager) InstallFromURLWithOptionsContext(ctx context.Context, url string, options PackageDownloadOptions) error {
	release, err := acquirePackageOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	if dirErr := pm.ensurePackageDirs(); dirErr != nil {
		return dirErr
	}
	stagedPath, _, err := pm.prepareDownloadedPackageContext(ctx, url, options, pm.getPackageStagingDir(), "package_download_*.part")
	if err != nil {
		return err
	}
	defer os.Remove(stagedPath)
	return pm.installFromSourceContext(ctx, stagedPath, true)
}

// PreviewFromURLWithOptionsContext downloads a package into staging and inspects it without installing it.
func (pm *PackageManager) PreviewFromURLWithOptionsContext(ctx context.Context, url string, options PackageDownloadOptions) (*PackageUploadPreview, error) {
	release, err := acquirePackageOperation(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if dirErr := pm.ensurePackageDirs(); dirErr != nil {
		return nil, dirErr
	}
	stagedPath, _, err := pm.prepareDownloadedPackageContext(ctx, url, options, pm.getPackageStagingDir(), "package_preview_download_*.part")
	if err != nil {
		return nil, err
	}
	defer os.Remove(stagedPath)
	return pm.previewFromSourceContext(ctx, stagedPath)
}

func acquirePackageOperation(ctx context.Context) (func(), error) {
	select {
	case packageOperations <- struct{}{}:
		return func() { <-packageOperations }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
