package version

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"agy-byom/internal/filelock"
)

const DefaultUpdateRepository = "minhdevtry/agy-byom"

var (
	ErrInvalidTarget  = errors.New("invalid update target")
	ErrUpdateUpstream = errors.New("update download failed")
	selfUpdateMu      sync.Mutex
)

const (
	maxReleaseMetadataBytes int64 = 64 << 10
	maxReleaseSumsBytes     int64 = 1 << 20
	maxReleaseBinaryBytes   int64 = 128 << 20
)

type UpdateOptions struct {
	Repository           string
	CurrentVersion       string
	ExecutablePath       string
	BuildOrigin          string
	GOOS                 string
	GOARCH               string
	LockPath             string
	HTTPClient           *http.Client
	AllowSourceReplace   bool
	ExpectedBinarySHA256 string
	Auto                 bool
	OnApplied            func(UpdateResult)
	BeforeSwap           func(context.Context) (func(), error)
	renameFile           func(string, string) error
	swapStageHook        func(string) error
	maxBinaryBytes       int64
}

type UpdateResult struct {
	Repository      string `json:"repository,omitempty"`
	BinarySHA256    string `json:"-"`
	CurrentVersion  string `json:"currentVersion"`
	LatestVersion   string `json:"latestVersion,omitempty"`
	UpToDate        bool   `json:"upToDate"`
	Applied         bool   `json:"applied"`
	Staged          bool   `json:"staged"`
	RestartRequired bool   `json:"restartRequired"`
	BinaryPath      string `json:"binaryPath,omitempty"`
	BackupPath      string `json:"backupPath,omitempty"`
	StagedPath      string `json:"stagedPath,omitempty"`
	StagedVersion   string `json:"stagedVersion,omitempty"`
}

type StagedUpdateInfo struct {
	Version    string `json:"version"`
	Repository string `json:"repository"`
	SHA256     string `json:"sha256"`
	StagedAt   string `json:"stagedAt"`
}

type StagedStageStatus struct {
	Repository string `json:"repository,omitempty"`
	Valid      bool   `json:"valid"`
	Present    bool   `json:"present"`
	Path       string `json:"path,omitempty"`
	Version    string `json:"version,omitempty"`
	Warning    string `json:"warning,omitempty"`
	Error      string `json:"error,omitempty"`
}

type updateRelease struct {
	TagName    string `json:"tag_name"`
	HTMLURL    string `json:"html_url"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Assets     []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

var (
	updateRepositoryPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?/[A-Za-z0-9._-]{1,100}$`)
	releaseVersionPattern   = regexp.MustCompile(`^[vV]?[0-9]{1,9}(?:\.[0-9]{1,9}){0,2}(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
)

// ReleaseAssetName is deliberately limited to the binaries published by the release workflow.
func ReleaseAssetName(goos, goarch string) (string, error) {
	switch goos {
	case "linux", "darwin":
		if goarch == "amd64" || goarch == "arm64" {
			return "agy-byom-" + goos + "-" + goarch, nil
		}
	case "windows":
		if goarch == "amd64" {
			return "agy-byom-windows-amd64.exe", nil
		}
	}
	return "", fmt.Errorf("%w: unsupported platform %s/%s", ErrInvalidTarget, goos, goarch)
}

// ValidateUpdateRepository checks the same owner/repository constraints as configuration validation.
func ValidateUpdateRepository(repo string) error {
	if repo == "" {
		return nil
	}
	if !updateRepositoryPattern.MatchString(repo) || strings.Contains(repo, "..") {
		return fmt.Errorf("%w: repository must be a valid owner/repo", ErrInvalidTarget)
	}
	return nil
}

func ReleaseAPIURLForRepo(repo string) (string, error) {
	if err := ValidateUpdateRepository(repo); err != nil {
		return "", err
	}
	if repo == "" {
		repo = DefaultUpdateRepository
	}
	return "https://api.github.com/repos/" + repo + "/releases/latest", nil
}

// TrustedGitHubUpdateURL permits only HTTPS release origins, including their redirect destinations.
func TrustedGitHubUpdateURL(u *url.URL) bool {
	if u == nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.Fragment != "" || strings.HasSuffix(u.Host, ":") || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "api.github.com", "github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com", "raw.githubusercontent.com":
		return true
	default:
		return false
	}
}

// IsEphemeralBinary identifies temporary Go test and build executables.
func IsEphemeralBinary(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	if strings.HasSuffix(base, ".test") || strings.HasSuffix(base, ".test.exe") || strings.HasPrefix(base, "go-build") {
		return true
	}
	for _, part := range strings.Split(filepath.Clean(filepath.Dir(path)), string(os.PathSeparator)) {
		if strings.HasPrefix(strings.ToLower(part), "go-build") {
			return true
		}
	}
	return false
}

// NewUpdateHTTPClient applies the trusted-origin and credential-stripping policy to release requests.
func NewUpdateHTTPClient(source *http.Client) *http.Client { return updateClient(source) }

// ValidateUpdateTarget checks a binary and its adjacent backup/staging paths without modifying them.
func ValidateUpdateTarget(path, origin string, allowSource bool) error {
	_, err := inspectUpdateTarget(path, origin, allowSource)
	return err
}

func updateClient(source *http.Client) *http.Client {
	client := http.Client{Timeout: 120 * time.Second}
	if source != nil {
		client = *source
	}
	client.Jar = nil
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 || !TrustedGitHubUpdateURL(req.URL) {
			return errors.New("untrusted update redirect")
		}
		for key := range req.Header {
			lower := strings.ToLower(key)
			if lower == "cookie" || strings.Contains(lower, "auth") || strings.Contains(lower, "token") || strings.Contains(lower, "key") || strings.Contains(lower, "secret") {
				req.Header.Del(key)
			}
		}
		return nil
	}
	return &client
}

func updateRequest(ctx context.Context, client *http.Client, rawURL string) (*http.Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil || !TrustedGitHubUpdateURL(u) {
		return nil, fmt.Errorf("%w: untrusted release URL", ErrUpdateUpstream)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUpdateUpstream, err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "agy-byom/"+Version)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUpdateUpstream, err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w: unexpected HTTP status %d", ErrUpdateUpstream, resp.StatusCode)
	}
	return resp, nil
}

func readUpdateData(ctx context.Context, client *http.Client, rawURL string, max int64) ([]byte, error) {
	resp, err := updateRequest(ctx, client, rawURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUpdateUpstream, err)
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%w: response exceeds size limit", ErrUpdateUpstream)
	}
	return data, nil
}

func fetchUpdateRelease(ctx context.Context, client *http.Client, repo string) (updateRelease, error) {
	var release updateRelease
	if UpdateCheckDisabled() {
		return release, fmt.Errorf("%w: update checks disabled via %s", ErrUpdateUpstream, UpdateCheckEnvVar)
	}
	apiURL, err := ReleaseAPIURLForRepo(repo)
	if err != nil {
		return release, err
	}
	data, err := readUpdateData(ctx, client, apiURL, maxReleaseMetadataBytes)
	if err != nil {
		return release, err
	}
	if err := json.Unmarshal(data, &release); err != nil {
		return release, fmt.Errorf("%w: invalid release metadata: %v", ErrUpdateUpstream, err)
	}
	if !releaseVersionPattern.MatchString(strings.TrimSpace(release.TagName)) || release.Draft || release.Prerelease {
		return release, fmt.Errorf("%w: no stable release", ErrUpdateUpstream)
	}
	return release, nil
}

// CheckUpdateRelease fetches only trusted release metadata, without downloading assets.
func CheckUpdateRelease(ctx context.Context, repo, currentVersion string, client *http.Client) (UpdateInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if currentVersion == "" {
		currentVersion = Version
	}
	info := UpdateInfo{CurrentVersion: currentVersion}
	release, err := fetchUpdateRelease(ctx, updateClient(client), repo)
	if err != nil {
		return info, err
	}
	info.LatestVersion = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(release.TagName), "v"), "V")
	if u, err := url.Parse(release.HTMLURL); err == nil && TrustedGitHubUpdateURL(u) {
		info.ReleaseURL = release.HTMLURL
	}
	info.UpdateAvailable = CompareSemver(info.LatestVersion, currentVersion) > 0
	info.CheckedAt = time.Now().UTC().Format(time.RFC3339)
	return info, nil
}

func releaseAssetURL(release updateRelease, name string) (string, error) {
	found := ""
	for _, asset := range release.Assets {
		if asset.Name != name {
			continue
		}
		if found != "" {
			return "", fmt.Errorf("%w: duplicate asset %s", ErrUpdateUpstream, name)
		}
		found = asset.URL
	}
	u, err := url.Parse(found)
	if found == "" || err != nil || !TrustedGitHubUpdateURL(u) {
		return "", fmt.Errorf("%w: missing or untrusted asset %s", ErrUpdateUpstream, name)
	}
	return found, nil
}

func releaseChecksum(data []byte, asset string) ([]byte, error) {
	var found []byte
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || strings.TrimPrefix(fields[1], "*") != asset {
			continue
		}
		if len(fields) != 2 {
			return nil, fmt.Errorf("%w: invalid checksum for %s", ErrUpdateUpstream, asset)
		}
		digest, err := hex.DecodeString(fields[0])
		if err != nil || len(digest) != sha256.Size {
			return nil, fmt.Errorf("%w: invalid checksum for %s", ErrUpdateUpstream, asset)
		}
		if found != nil && subtle.ConstantTimeCompare(found, digest) != 1 {
			return nil, fmt.Errorf("%w: conflicting checksums for %s", ErrUpdateUpstream, asset)
		}
		found = digest
	}
	if found == nil {
		return nil, fmt.Errorf("%w: missing checksum for %s", ErrUpdateUpstream, asset)
	}
	return found, nil
}

func inspectUpdateTarget(path, origin string, allowSource bool) (os.FileInfo, error) {
	if path == "" || IsEphemeralBinary(path) {
		return nil, fmt.Errorf("%w: empty or temporary executable", ErrInvalidTarget)
	}
	if origin != "release" && !allowSource {
		return nil, fmt.Errorf("%w: source builds require explicit force", ErrInvalidTarget)
	}
	dirInfo, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: executable directory is unavailable or unsafe", ErrInvalidTarget)
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, fmt.Errorf("%w: executable is missing, empty, or unsafe", ErrInvalidTarget)
	}
	for _, suffix := range []string{".bak", ".new", ".new.meta"} {
		entry, err := os.Lstat(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !entry.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: unsafe update path %s", ErrInvalidTarget, path+suffix)
		}
	}
	return info, nil
}

func updateLockPath(opts UpdateOptions) string {
	if opts.LockPath != "" {
		return opts.LockPath
	}
	path, err := filepath.Abs(opts.ExecutablePath)
	if err != nil {
		return ""
	}
	path = filepath.Clean(path)
	dir := filepath.Dir(path)
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != "" {
		dir = filepath.Clean(resolved)
	}
	key := filepath.Join(dir, filepath.Base(path))
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	digest := sha256.Sum256([]byte(key))
	return filepath.Join(dir, ".agy-byom-update-"+hex.EncodeToString(digest[:8])+".lock")
}

// openUpdateFile hashes an existing regular file without trusting a replaced symlink.
func openUpdateFile(path string, limit int64) (*os.File, []byte, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: unsafe update file %s", ErrInvalidTarget, path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: open %s: %v", ErrInvalidTarget, path, err)
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) {
		_ = file.Close()
		return nil, nil, fmt.Errorf("%w: update file changed while opening %s", ErrInvalidTarget, path)
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(file, limit+1))
	if err == nil && n > limit {
		err = errors.New("existing file exceeds size limit")
	}
	if err == nil {
		_, err = file.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = file.Close()
		return nil, nil, fmt.Errorf("%w: read %s: %v", ErrInvalidTarget, path, err)
	}
	return file, hash.Sum(nil), nil
}

// FileSHA256 hashes a regular executable without trusting a replaced symlink.
func FileSHA256(path string) (string, error) {
	file, digest, err := openUpdateFile(path, maxReleaseBinaryBytes)
	if err != nil {
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest), nil
}

func verifyExpectedBinary(path, expected string) error {
	if expected == "" {
		return nil
	}
	want, err := hex.DecodeString(expected)
	if err != nil || len(want) != sha256.Size {
		return fmt.Errorf("%w: invalid expected executable digest; restart and retry", ErrInvalidTarget)
	}
	got, err := FileSHA256(path)
	if err != nil {
		return fmt.Errorf("%w: cannot verify executable; restart and retry: %v", ErrInvalidTarget, err)
	}
	actual, _ := hex.DecodeString(got)
	if subtle.ConstantTimeCompare(actual, want) != 1 {
		return fmt.Errorf("%w: executable changed; restart and retry", ErrInvalidTarget)
	}
	return nil
}

func copyVerifiedExecutableBackup(srcPath, dir string, maxBytes int64) (string, error) {
	src, want, err := openUpdateFile(srcPath, maxBytes)
	if err != nil {
		return "", err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".agy-byom-bak-*.tmp")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(name)
		}
	}()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(src, maxBytes+1))
	if err == nil && (n == 0 || n > maxBytes || subtle.ConstantTimeCompare(hash.Sum(nil), want) != 1) {
		err = errors.New("executable changed while copying backup")
	}
	if err == nil && runtime.GOOS != "windows" {
		err = tmp.Chmod(info.Mode().Perm())
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", fmt.Errorf("backup executable: %w", err)
	}
	keep = true
	return name, nil
}

func readStagedUpdateInfo(path string) (StagedUpdateInfo, error) {
	var meta StagedUpdateInfo
	file, _, err := openUpdateFile(path, maxReleaseMetadataBytes)
	if err != nil {
		return meta, err
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return meta, err
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return meta, err
	}
	digest, err := hex.DecodeString(meta.SHA256)
	_, timeErr := time.Parse(time.RFC3339, meta.StagedAt)
	if !releaseVersionPattern.MatchString(meta.Version) || meta.Repository == "" || ValidateUpdateRepository(meta.Repository) != nil || err != nil || len(digest) != sha256.Size || timeErr != nil {
		return meta, errors.New("invalid staged update metadata")
	}
	return meta, nil
}

func removeStageFiles(path string) error {
	for _, suffix := range []string{".new", ".new.meta"} {
		name := path + suffix
		info, err := os.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: unsafe update path %s", ErrInvalidTarget, name)
		}
		if err := os.Remove(name); err != nil {
			return err
		}
	}
	return nil
}

// InspectStagedUpdate verifies that a staged binary still matches its release metadata.
func InspectStagedUpdate(exePath, currentVersion, repo, origin string, maxBytes int64) StagedStageStatus {
	status := StagedStageStatus{Path: exePath + ".new"}
	info, err := os.Lstat(status.Path)
	if errors.Is(err, os.ErrNotExist) {
		status.Path = ""
		return status
	}
	status.Present = true
	invalid := func(warning string, err error) StagedStageStatus {
		status.Warning = warning
		if err != nil {
			status.Error = err.Error()
		}
		return status
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return invalid("unsafe_file", err)
	}
	if _, err := inspectUpdateTarget(exePath, origin, true); err != nil {
		return invalid("unsafe_file", err)
	}
	meta, err := readStagedUpdateInfo(exePath + ".new.meta")
	if errors.Is(err, os.ErrNotExist) {
		return invalid("missing_meta", err)
	}
	if err != nil {
		return invalid("invalid_meta", err)
	}
	status.Version, status.Repository = meta.Version, meta.Repository
	if repo == "" {
		repo = DefaultUpdateRepository
	}
	if ValidateUpdateRepository(repo) != nil || !strings.EqualFold(meta.Repository, repo) {
		return invalid("repo_mismatch", nil)
	}
	if currentVersion == "" {
		currentVersion = Version
	}
	if CompareSemver(meta.Version, currentVersion) <= 0 {
		return invalid("stale_version", nil)
	}
	if maxBytes <= 0 {
		maxBytes = maxReleaseBinaryBytes
	}
	staged, stagedHash, err := openUpdateFile(status.Path, maxBytes)
	if err != nil {
		return invalid("unsafe_file", err)
	}
	_ = staged.Close()
	want, _ := hex.DecodeString(meta.SHA256)
	if subtle.ConstantTimeCompare(stagedHash, want) != 1 {
		return invalid("hash_mismatch", nil)
	}
	exe, exeHash, err := openUpdateFile(exePath, maxBytes)
	if err != nil {
		return invalid("unsafe_file", err)
	}
	_ = exe.Close()
	if subtle.ConstantTimeCompare(exeHash, stagedHash) == 1 {
		return invalid("already_installed", nil)
	}
	status.Valid = true
	return status
}

func writeStagedUpdateInfo(path string, meta StagedUpdateInfo, rename func(string, string) error) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".agy-byom-meta-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%w: unsafe metadata path %s", ErrInvalidTarget, path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return rename(tmp.Name(), path)
}

func ensureUpdateLockDir(lockPath string) error {
	if lockPath == "" {
		return fmt.Errorf("%w: invalid lock path", ErrInvalidTarget)
	}
	dir := filepath.Dir(lockPath)
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("%w: create lock directory: %v", ErrInvalidTarget, err)
		}
		info, err = os.Stat(dir)
	}
	if err != nil || !info.IsDir() {
		return fmt.Errorf("%w: unsafe lock directory", ErrInvalidTarget)
	}
	return nil
}

// ApplyUpdate verifies a release and replaces or stages it without executing it or restarting any process.
func ApplyUpdate(ctx context.Context, opts UpdateOptions) (UpdateResult, error) {
	var result UpdateResult
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if opts.ExecutablePath == "" {
		path, err := os.Executable()
		if err != nil {
			return result, fmt.Errorf("%w: %v", ErrInvalidTarget, err)
		}
		opts.ExecutablePath = strings.TrimSuffix(path, " (deleted)")
	}
	if opts.BuildOrigin == "" {
		opts.BuildOrigin = BuildOrigin
	}
	if opts.CurrentVersion == "" {
		opts.CurrentVersion = Version
	}
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.GOARCH == "" {
		opts.GOARCH = runtime.GOARCH
	}
	if opts.renameFile == nil {
		opts.renameFile = replaceUpdateFile
	}
	if opts.maxBinaryBytes <= 0 {
		opts.maxBinaryBytes = maxReleaseBinaryBytes
	}
	result.CurrentVersion = opts.CurrentVersion
	asset, err := ReleaseAssetName(opts.GOOS, opts.GOARCH)
	if err != nil {
		return result, err
	}
	if err = ValidateUpdateRepository(opts.Repository); err != nil {
		return result, err
	}
	result.Repository = opts.Repository
	if result.Repository == "" {
		result.Repository = DefaultUpdateRepository
	}
	if _, err = inspectUpdateTarget(opts.ExecutablePath, opts.BuildOrigin, opts.AllowSourceReplace); err != nil {
		return result, err
	}

	selfUpdateMu.Lock()
	defer selfUpdateMu.Unlock()
	lockPath := updateLockPath(opts)
	if err := ensureUpdateLockDir(lockPath); err != nil {
		return result, err
	}
	if info, err := os.Lstat(lockPath); err == nil && !info.Mode().IsRegular() {
		return result, fmt.Errorf("%w: unsafe lock path", ErrInvalidTarget)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	unlock, err := filelock.Acquire(ctx, lockPath, 10*time.Second)
	if err != nil {
		return result, fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	defer unlock()
	info, err := inspectUpdateTarget(opts.ExecutablePath, opts.BuildOrigin, opts.AllowSourceReplace)
	if err != nil {
		return result, err
	}
	if err := verifyExpectedBinary(opts.ExecutablePath, opts.ExpectedBinarySHA256); err != nil {
		return result, err
	}
	client := updateClient(opts.HTTPClient)
	release, err := fetchUpdateRelease(ctx, client, opts.Repository)
	if err != nil {
		return result, err
	}
	result.LatestVersion = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(release.TagName), "v"), "V")
	if err := verifyExpectedBinary(opts.ExecutablePath, opts.ExpectedBinarySHA256); err != nil {
		return result, err
	}
	if meta, err := readStagedUpdateInfo(opts.ExecutablePath + ".new.meta"); err == nil {
		stage := InspectStagedUpdate(opts.ExecutablePath, opts.CurrentVersion, meta.Repository, opts.BuildOrigin, opts.maxBinaryBytes)
		repo := opts.Repository
		if repo == "" {
			repo = DefaultUpdateRepository
		}
		cmp := CompareSemver(stage.Version, result.LatestVersion)
		if stage.Valid && (cmp > 0 || (cmp == 0 && opts.Auto && !strings.EqualFold(meta.Repository, repo))) {
			return result, fmt.Errorf("%w: a newer or different-repository verified update is already staged", ErrInvalidTarget)
		}
	}
	if CompareSemver(result.LatestVersion, opts.CurrentVersion) <= 0 {
		result.UpToDate = true
		if meta, err := readStagedUpdateInfo(opts.ExecutablePath + ".new.meta"); err == nil && CompareSemver(meta.Version, opts.CurrentVersion) <= 0 {
			if err := removeStageFiles(opts.ExecutablePath); err != nil {
				return result, err
			}
		}
		return result, nil
	}
	binaryURL, err := releaseAssetURL(release, asset)
	if err != nil {
		return result, err
	}
	sumsURL, err := releaseAssetURL(release, "SHA256SUMS.txt")
	if err != nil {
		return result, err
	}
	sums, err := readUpdateData(ctx, client, sumsURL, maxReleaseSumsBytes)
	if err != nil {
		return result, err
	}
	want, err := releaseChecksum(sums, asset)
	if err != nil {
		return result, err
	}
	existing, existingHash, err := openUpdateFile(opts.ExecutablePath, opts.maxBinaryBytes)
	if err != nil {
		return result, err
	}
	_ = existing.Close()
	if subtle.ConstantTimeCompare(existingHash, want) == 1 {
		if err := verifyExpectedBinary(opts.ExecutablePath, opts.ExpectedBinarySHA256); err != nil {
			return result, err
		}
		if err := removeStageFiles(opts.ExecutablePath); err != nil {
			return result, err
		}
		result.Applied, result.RestartRequired, result.BinaryPath = true, true, opts.ExecutablePath
		result.BinarySHA256 = hex.EncodeToString(want)
		if backup, err := os.Lstat(opts.ExecutablePath + ".bak"); err == nil && backup.Mode().IsRegular() {
			result.BackupPath = opts.ExecutablePath + ".bak"
		}
		if opts.OnApplied != nil {
			opts.OnApplied(result)
		}
		return result, nil
	}
	var body io.ReadCloser
	reuseStage := false
	stagedFile, stagedHash, err := openUpdateFile(opts.ExecutablePath+".new", opts.maxBinaryBytes)
	if err == nil {
		if subtle.ConstantTimeCompare(stagedHash, want) == 1 {
			body, reuseStage = stagedFile, true
		} else {
			_ = stagedFile.Close()
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	if body == nil {
		resp, err := updateRequest(ctx, client, binaryURL)
		if err != nil {
			return result, err
		}
		body = resp.Body
	}
	defer body.Close()
	tmp, err := os.CreateTemp(filepath.Dir(opts.ExecutablePath), ".agy-byom-update-*.tmp")
	if err != nil {
		return result, fmt.Errorf("%w: create download: %v", ErrInvalidTarget, err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(body, opts.maxBinaryBytes+1))
	if closeErr := body.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr == nil && (n == 0 || n > opts.maxBinaryBytes) {
		copyErr = errors.New("binary is empty or exceeds size limit")
	}
	if copyErr == nil && subtle.ConstantTimeCompare(hash.Sum(nil), want) != 1 {
		copyErr = errors.New("checksum mismatch")
	}
	if copyErr == nil && runtime.GOOS != "windows" {
		copyErr = tmp.Chmod(info.Mode().Perm() | 0o700)
	}
	if copyErr == nil {
		copyErr = tmp.Sync()
	}
	if closeErr := tmp.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return result, fmt.Errorf("%w: %v", ErrUpdateUpstream, copyErr)
	}
	if _, err := inspectUpdateTarget(opts.ExecutablePath, opts.BuildOrigin, opts.AllowSourceReplace); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if opts.BeforeSwap != nil {
		release, err := opts.BeforeSwap(ctx)
		if err != nil {
			return result, err
		}
		if release != nil {
			defer release()
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
	}
	if err := verifyExpectedBinary(opts.ExecutablePath, opts.ExpectedBinarySHA256); err != nil {
		return result, err
	}
	updated, err := swapVerifiedUpdate(opts, result, tmpPath, want, reuseStage)
	if updated.Applied {
		updated.BinarySHA256 = hex.EncodeToString(want)
	}
	if (updated.Applied || updated.Staged) && opts.OnApplied != nil {
		opts.OnApplied(updated)
	}
	return updated, err
}

func swapVerifiedUpdate(opts UpdateOptions, result UpdateResult, tmpPath string, want []byte, reuseStage bool) (UpdateResult, error) {
	path, backup, staged := opts.ExecutablePath, opts.ExecutablePath+".bak", opts.ExecutablePath+".new"
	rename := opts.renameFile
	stage := func() (UpdateResult, error) {
		entry, err := os.Lstat(staged)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return result, err
		}
		if err == nil && !entry.Mode().IsRegular() {
			return result, fmt.Errorf("%w: unsafe staging path %s", ErrInvalidTarget, staged)
		}
		matchedStage := false
		if reuseStage && err == nil {
			file, digest, err := openUpdateFile(staged, opts.maxBinaryBytes)
			if err != nil {
				return result, err
			}
			_ = file.Close()
			matchedStage = subtle.ConstantTimeCompare(digest, want) == 1
		}
		if !matchedStage {
			if err := rename(tmpPath, staged); err != nil {
				return result, fmt.Errorf("stage verified update: %w", err)
			}
		}
		repo := opts.Repository
		if repo == "" {
			repo = DefaultUpdateRepository
		}
		meta := StagedUpdateInfo{Version: result.LatestVersion, Repository: repo, SHA256: hex.EncodeToString(want), StagedAt: time.Now().UTC().Format(time.RFC3339)}
		if err := writeStagedUpdateInfo(staged+".meta", meta, rename); err != nil {
			if !matchedStage {
				_ = os.Remove(staged)
			}
			return result, fmt.Errorf("write stage metadata: %w", err)
		}
		result.Staged, result.RestartRequired, result.StagedPath, result.StagedVersion = true, true, staged, result.LatestVersion
		return result, nil
	}
	tmpBackup, err := copyVerifiedExecutableBackup(path, filepath.Dir(path), opts.maxBinaryBytes)
	if err != nil {
		return result, err
	}
	defer os.Remove(tmpBackup)
	if opts.swapStageHook != nil {
		if err := opts.swapStageHook("after-backup-copy"); err != nil {
			return result, err
		}
	}
	oldBackup := ""
	if _, err := os.Lstat(backup); err == nil {
		placeholder, err := os.CreateTemp(filepath.Dir(path), ".agy-byom-backup-*.tmp")
		if err != nil {
			return result, err
		}
		oldBackup = placeholder.Name()
		if err := placeholder.Close(); err != nil {
			_ = os.Remove(oldBackup)
			return result, err
		}
		if err := rename(backup, oldBackup); err != nil {
			_ = os.Remove(oldBackup)
			if updateFileLocked(err) {
				return stage()
			}
			return result, err
		}
	}
	newBackupPresent := false
	restoreOldBackup := func() error {
		if oldBackup != "" {
			if err := rename(oldBackup, backup); err != nil {
				return fmt.Errorf("could not restore previous backup %s: %w", oldBackup, err)
			}
		} else if newBackupPresent {
			if err := os.Remove(backup); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("could not remove new backup %s: %w", backup, err)
			}
		}
		return nil
	}
	if err := rename(tmpBackup, backup); err != nil {
		if restoreErr := restoreOldBackup(); restoreErr != nil {
			return result, restoreErr
		}
		if updateFileLocked(err) {
			return stage()
		}
		return result, fmt.Errorf("backup executable: %w", err)
	}
	newBackupPresent = true
	if opts.swapStageHook != nil {
		if err := opts.swapStageHook("before-replace"); err != nil {
			if restoreErr := restoreOldBackup(); restoreErr != nil {
				return result, restoreErr
			}
			return result, err
		}
	}
	if err := rename(tmpPath, path); err != nil {
		if restoreErr := restoreOldBackup(); restoreErr != nil {
			return result, restoreErr
		}
		if updateFileLocked(err) {
			return stage()
		}
		return result, fmt.Errorf("replace executable: %w", err)
	}
	result.Applied, result.RestartRequired, result.BinaryPath, result.BackupPath = true, true, path, backup
	if oldBackup != "" {
		if err := os.Remove(oldBackup); err != nil {
			return result, fmt.Errorf("update applied; remove previous backup %s: %w", oldBackup, err)
		}
	}
	if err := removeStageFiles(path); err != nil {
		return result, fmt.Errorf("update applied; remove old stage: %w", err)
	}
	return result, nil
}
