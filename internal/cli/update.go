package cli

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/ui"
	"github.com/spf13/cobra"
)

const (
	// githubReleasesURL is the GitHub API endpoint for releases
	githubReleasesURL = "https://api.github.com/repos/rileyhilliard/rr/releases/latest"

	// updateCheckCacheTTL is how long to cache the update check result
	updateCheckCacheTTL = 24 * time.Hour

	// updateCheckTimeout is the max time to wait for the GitHub API
	updateCheckTimeout = 3 * time.Second

	// releasesPageURL lists every release for a manual download
	releasesPageURL = "https://github.com/rileyhilliard/rr/releases"

	// checksumsAssetName is the release file listing each archive's SHA-256
	// (checksum.name_template in .goreleaser.yaml)
	checksumsAssetName = "checksums.txt"

	// checksumsTimeout is the max time to wait for the checksums file
	checksumsTimeout = 30 * time.Second

	// updateTempPattern names the files an update makes in the install directory
	updateTempPattern = ".rr-update-*"

	// goInstallCommand installs rr from source
	goInstallCommand = "go install github.com/rileyhilliard/rr/cmd/rr@latest"
)

// githubRelease represents the relevant fields from GitHub's release API
type githubRelease struct {
	TagName string `json:"tag_name"`
	HTMLURL string `json:"html_url"`
}

// updateCache stores cached update check results
type updateCache struct {
	LatestVersion string    `json:"latest_version"`
	CheckedAt     time.Time `json:"checked_at"`
}

// getCacheDir returns the cache directory for rr
func getCacheDir() (string, error) {
	// Prefer XDG_CACHE_HOME, fall back to ~/.cache
	cacheDir := os.Getenv("XDG_CACHE_HOME")
	if cacheDir == "" {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("get home dir: %w", err)
		}
		cacheDir = filepath.Join(homeDir, ".cache")
	}
	return filepath.Join(cacheDir, "rr"), nil
}

// getCachePath returns the path to the update check cache file
func getCachePath() (string, error) {
	cacheDir, err := getCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cacheDir, "update-check"), nil
}

// readUpdateCache reads the cached update check result
func readUpdateCache() (*updateCache, error) {
	cachePath, err := getCachePath()
	if err != nil {
		return nil, err
	}

	data, err := os.ReadFile(cachePath)
	if err != nil {
		return nil, err
	}

	var cache updateCache
	if err := json.Unmarshal(data, &cache); err != nil {
		return nil, err
	}

	return &cache, nil
}

// writeUpdateCache writes the update check result to cache
func writeUpdateCache(cache *updateCache) error {
	cachePath, err := getCachePath()
	if err != nil {
		return err
	}

	// Ensure cache directory exists
	cacheDir := filepath.Dir(cachePath)
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		return fmt.Errorf("create cache dir: %w", err)
	}

	data, err := json.Marshal(cache)
	if err != nil {
		return err
	}

	return os.WriteFile(cachePath, data, 0644)
}

// isCacheValid returns true if the cache is still within TTL
func isCacheValid(cache *updateCache) bool {
	return time.Since(cache.CheckedAt) < updateCheckCacheTTL
}

// fetchLatestVersion fetches the latest version from GitHub
func fetchLatestVersion() (string, error) {
	client := &http.Client{Timeout: updateCheckTimeout}

	req, err := http.NewRequest("GET", githubReleasesURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github.v3+json")
	req.Header.Set("User-Agent", "rr-cli")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github api returned %d", resp.StatusCode)
	}

	var release githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return "", err
	}

	return release.TagName, nil
}

// normalizeVersion removes 'v' prefix and returns cleaned version string
func normalizeVersion(v string) string {
	return strings.TrimPrefix(v, "v")
}

// parseVersion parses a semver string into major, minor, patch integers.
// Returns (0, 0, 0) if parsing fails.
func parseVersion(v string) (major, minor, patch int) {
	v = normalizeVersion(v)
	parts := strings.Split(v, ".")
	if len(parts) >= 1 {
		_, _ = fmt.Sscanf(parts[0], "%d", &major)
	}
	if len(parts) >= 2 {
		_, _ = fmt.Sscanf(parts[1], "%d", &minor)
	}
	if len(parts) >= 3 {
		// Handle versions like "1.0.0-beta" by taking only the numeric prefix
		patchStr := parts[2]
		if idx := strings.IndexAny(patchStr, "-+"); idx > 0 {
			patchStr = patchStr[:idx]
		}
		_, _ = fmt.Sscanf(patchStr, "%d", &patch)
	}
	return
}

// isNewerVersion returns true if latest is newer than current
// Properly compares semver versions numerically
func isNewerVersion(current, latest string) bool {
	// Normalize both versions
	current = normalizeVersion(current)
	latest = normalizeVersion(latest)

	// Don't compare dev versions
	if current == "dev" || current == "" {
		return false
	}

	// Parse and compare numerically
	curMajor, curMinor, curPatch := parseVersion(current)
	latMajor, latMinor, latPatch := parseVersion(latest)

	if latMajor != curMajor {
		return latMajor > curMajor
	}
	if latMinor != curMinor {
		return latMinor > curMinor
	}
	return latPatch > curPatch
}

// checkForUpdate checks if a newer version is available
// Returns the latest version if an update is available, empty string otherwise
func checkForUpdate() string {
	// Check if update checks are disabled
	if os.Getenv("RR_NO_UPDATE_CHECK") == "1" {
		return ""
	}

	// Try to read from cache first
	cache, err := readUpdateCache()
	if err == nil && isCacheValid(cache) {
		if isNewerVersion(version, cache.LatestVersion) {
			return cache.LatestVersion
		}
		return ""
	}

	// Cache is stale or doesn't exist - fetch in background
	// For the version command, we do a quick synchronous check
	// but with a short timeout so it doesn't block
	latest, err := fetchLatestVersion()
	if err != nil {
		// Silently fail - don't bother the user with network errors
		return ""
	}

	// Update cache
	newCache := &updateCache{
		LatestVersion: latest,
		CheckedAt:     time.Now(),
	}
	// Ignore cache write errors - not critical
	_ = writeUpdateCache(newCache)

	if isNewerVersion(version, latest) {
		return latest
	}

	return ""
}

// checkAndDisplayUpdate checks for updates and displays a notice if available
func checkAndDisplayUpdate() {
	latest := checkForUpdate()
	if latest == "" {
		return
	}

	fmt.Println()
	fmt.Printf("A new version is available: %s\n", formatVersion(latest))
	fmt.Println("Update with: rr update")
}

// RefreshUpdateCache forces a refresh of the update cache in the background
// This can be called during other operations to keep the cache fresh
func RefreshUpdateCache() {
	// Check if update checks are disabled
	if os.Getenv("RR_NO_UPDATE_CHECK") == "1" {
		return
	}

	// Check if cache is still valid
	cache, err := readUpdateCache()
	if err == nil && isCacheValid(cache) {
		return
	}

	// Refresh in background
	go func() {
		latest, err := fetchLatestVersion()
		if err != nil {
			return
		}
		newCache := &updateCache{
			LatestVersion: latest,
			CheckedAt:     time.Now(),
		}
		_ = writeUpdateCache(newCache)
	}()
}

// UpdateOptions holds options for the update command.
type UpdateOptions struct {
	Force bool // Force update even if already on latest
	Check bool // Just check for updates, don't install
}

// githubReleaseAsset represents an asset in a GitHub release
type githubReleaseAsset struct {
	Name        string `json:"name"`
	DownloadURL string `json:"browser_download_url"`
	Size        int64  `json:"size"`
}

// githubReleaseWithAssets extends githubRelease with asset information
type githubReleaseWithAssets struct {
	TagName string               `json:"tag_name"`
	HTMLURL string               `json:"html_url"`
	Assets  []githubReleaseAsset `json:"assets"`
}

// fetchLatestRelease fetches the latest release info including assets
func fetchLatestRelease() (*githubReleaseWithAssets, error) {
	client := &http.Client{Timeout: 30 * time.Second}

	req, err := http.NewRequest("GET", githubReleasesURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github.v3+json")
	req.Header.Set("User-Agent", "rr-cli")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github api returned %d", resp.StatusCode)
	}

	var release githubReleaseWithAssets
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return nil, err
	}

	return &release, nil
}

// getAssetName returns the expected asset name for the current platform
func getAssetName() string {
	ext := "tar.gz"
	if runtime.GOOS == "windows" {
		ext = "zip"
	}
	return fmt.Sprintf("rr_%s_%s.%s", runtime.GOOS, runtime.GOARCH, ext)
}

// findAsset finds the appropriate asset for the current platform
func findAsset(release *githubReleaseWithAssets) *githubReleaseAsset {
	return findAssetByName(release, getAssetName())
}

// findAssetByName returns the release's asset called name, or nil.
func findAssetByName(release *githubReleaseWithAssets, name string) *githubReleaseAsset {
	for _, asset := range release.Assets {
		if asset.Name == name {
			return &asset
		}
	}
	return nil
}

// publishedChecksum returns the SHA-256 the release lists for assetName. A
// release without that entry is an error, so nothing unverified is installed.
func publishedChecksum(release *githubReleaseWithAssets, assetName string) (string, error) {
	asset := findAssetByName(release, checksumsAssetName)
	if asset == nil {
		return "", errors.New(errors.ErrExec,
			fmt.Sprintf("Release %s has no %s, so the download can't be verified", release.TagName, checksumsAssetName),
			"The release may still be publishing. Try again in a few minutes, or see "+releasesPageURL)
	}

	client := &http.Client{Timeout: checksumsTimeout}
	resp, err := client.Get(asset.DownloadURL)
	if err != nil {
		return "", checksumsDownloadError(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", errors.New(errors.ErrExec,
			fmt.Sprintf("GitHub returned %s for %s, so the download can't be verified", resp.Status, checksumsAssetName),
			"Try again later, or see "+releasesPageURL)
	}

	checksum, err := findChecksum(resp.Body, assetName)
	if err != nil {
		return "", checksumsDownloadError(err)
	}
	if checksum == "" {
		return "", errors.New(errors.ErrExec,
			fmt.Sprintf("%s has no entry for %s, so the download can't be verified", checksumsAssetName, assetName),
			"This is a problem with the release. Pick another one from "+releasesPageURL)
	}
	return checksum, nil
}

// checksumsDownloadError reports a connection that failed before the whole
// checksums file arrived.
func checksumsDownloadError(err error) error {
	return errors.WrapWithCode(err, errors.ErrExec,
		fmt.Sprintf("Couldn't download %s to verify the update", checksumsAssetName),
		"Check your internet connection and try again.")
}

// findChecksum returns the checksum for name in sha256sum's format, one
// "<checksum>  <name>" per line, or "" when name isn't listed.
func findChecksum(checksums io.Reader, name string) (string, error) {
	scanner := bufio.NewScanner(checksums)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && fields[1] == name {
			return fields[0], nil
		}
	}
	return "", scanner.Err()
}

// verifyChecksum checks that the archive at path, downloaded as assetName, has
// the SHA-256 want.
func verifyChecksum(path, assetName, want string) error {
	file, err := os.Open(path)
	if err != nil {
		return errors.WrapWithCode(err, errors.ErrExec,
			"Couldn't read the downloaded archive to verify it",
			"Try running 'rr update' again.")
	}
	defer file.Close()

	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return errors.WrapWithCode(err, errors.ErrExec,
			"Couldn't read the downloaded archive to verify it",
			"Try running 'rr update' again.")
	}

	if got := fmt.Sprintf("%x", hash.Sum(nil)); got != want {
		return errors.WrapWithCode(fmt.Errorf("expected SHA-256 %s, got %s", want, got), errors.ErrExec,
			fmt.Sprintf("The downloaded %s doesn't match its published checksum", assetName),
			"Nothing was installed. Try again, and if it keeps failing, report it at https://github.com/rileyhilliard/rr/issues")
	}
	return nil
}

// downloadFile downloads a file from a URL to a temporary location
func downloadFile(url string, progress *ui.InlineProgress) (string, error) {
	client := &http.Client{Timeout: 5 * time.Minute}

	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download returned %d", resp.StatusCode)
	}

	// Create temp file
	tmpFile, err := os.CreateTemp("", "rr-update-*")
	if err != nil {
		return "", err
	}
	defer tmpFile.Close()

	// Copy with progress tracking
	var reader io.Reader = resp.Body
	if progress != nil {
		reader = &progressReader{
			reader:   resp.Body,
			total:    resp.ContentLength,
			progress: progress,
		}
	}

	if _, err := io.Copy(tmpFile, reader); err != nil {
		os.Remove(tmpFile.Name())
		return "", err
	}

	return tmpFile.Name(), nil
}

// progressReader wraps an io.Reader to track download progress
type progressReader struct {
	reader   io.Reader
	total    int64
	read     int64
	progress *ui.InlineProgress
}

func (pr *progressReader) Read(p []byte) (int, error) {
	n, err := pr.reader.Read(p)
	pr.read += int64(n)

	if pr.progress != nil && pr.total > 0 {
		percent := float64(pr.read) / float64(pr.total)
		pr.progress.Update(percent, "", "", pr.read)
	}

	return n, err
}

// extractFromTarGz extracts rr binary from a tar.gz archive
func extractFromTarGz(archivePath, destPath string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()

	gzReader, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gzReader.Close()

	tarReader := tar.NewReader(gzReader)

	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		// Look for the rr binary
		if header.Typeflag == tar.TypeReg && (header.Name == "rr" || strings.HasSuffix(header.Name, "/rr")) {
			return writeExecutable(tarReader, destPath)
		}
	}

	return errors.New(errors.ErrExec,
		"rr binary not found in archive",
		"The downloaded release archive doesn't contain the rr binary. This might be a corrupted download or an issue with the release.")
}

// writeExecutable replaces destPath with an executable read from reader. The
// new file is complete before it's renamed over destPath, so a failure leaves
// the old one as it was.
func writeExecutable(reader io.Reader, destPath string) error {
	tmpPath, err := writeTempExecutable(reader, filepath.Dir(destPath))
	if err != nil {
		return err
	}

	if err := os.Rename(tmpPath, destPath); err != nil {
		os.Remove(tmpPath)
		return errors.WrapWithCode(err, errors.ErrExec,
			fmt.Sprintf("Couldn't replace %s", destPath),
			"It may belong to another user in a sticky directory, where only a file's owner can replace it. Try: sudo rr update")
	}
	return nil
}

// writeTempExecutable writes reader to a new file in dir that every user can
// run, and returns its path. The name is unique, so a leftover from an
// interrupted update or a second update running now can't get in the way.
func writeTempExecutable(reader io.Reader, dir string) (string, error) {
	out, err := os.CreateTemp(dir, updateTempPattern)
	if err != nil {
		return "", errors.WrapWithCode(err, errors.ErrExec,
			"Couldn't create temporary file for update",
			"Check that you have write permissions in the rr install directory.")
	}

	if _, err := io.Copy(out, reader); err != nil {
		out.Close()
		os.Remove(out.Name())
		return "", errors.WrapWithCode(err, errors.ErrExec,
			"Failed to write the new binary",
			"Check available disk space and try again.")
	}

	// Chmod isn't filtered by the umask, which can be 077 under sudo.
	// #nosec G302 - executable needs 0755 permissions
	if err := out.Chmod(0o755); err != nil {
		out.Close()
		os.Remove(out.Name())
		return "", errors.WrapWithCode(err, errors.ErrExec,
			"Couldn't make the new binary executable",
			"Check that the rr install directory's filesystem supports file permissions.")
	}

	if err := out.Close(); err != nil {
		os.Remove(out.Name())
		return "", errors.WrapWithCode(err, errors.ErrExec,
			"Failed to save the new binary",
			"Check available disk space and try again.")
	}
	return out.Name(), nil
}

// getCurrentBinaryPath returns the path to the currently running binary
func getCurrentBinaryPath() (string, error) {
	execPath, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(execPath)
}

// updateEnv is what an update reads from outside: the platform, the latest
// release, and the binary to replace.
type updateEnv struct {
	goos         string
	fetchRelease func() (*githubReleaseWithAssets, error)
	binaryPath   func() (string, error)
}

// Update checks for and installs the latest version of rr
func Update(opts UpdateOptions) error {
	return runUpdate(opts, updateEnv{
		goos:         runtime.GOOS,
		fetchRelease: fetchLatestRelease,
		binaryPath:   getCurrentBinaryPath,
	})
}

// runUpdate is Update with its environment passed in, so tests never reach
// GitHub or replace the binary they run from.
func runUpdate(opts UpdateOptions, env updateEnv) error {
	currentVersion := version

	// Check-only mode
	if opts.Check {
		return checkAndPrintUpdate(currentVersion)
	}

	if env.goos == "windows" {
		return errors.New(errors.ErrExec,
			"rr update isn't supported on Windows",
			"Run rr in WSL, or download the Windows zip from "+releasesPageURL+" and replace rr.exe yourself.")
	}

	// Fetch latest release
	spinner := ui.NewSpinner("Checking for updates")
	spinner.Start()

	release, err := env.fetchRelease()
	if err != nil {
		spinner.Fail()
		return errors.WrapWithCode(err, errors.ErrExec,
			"Couldn't check for updates",
			"Make sure you have internet connectivity and try again.")
	}

	latestVersion := release.TagName
	spinner.Success()

	// Check if update is needed
	if !opts.Force && !isNewerVersion(currentVersion, latestVersion) {
		printUpToDate(currentVersion)
		return nil
	}

	// Get current binary path
	binaryPath, err := env.binaryPath()
	if err != nil {
		return errors.WrapWithCode(err, errors.ErrExec,
			"Couldn't locate the current binary",
			"Try reinstalling with: "+goInstallCommand)
	}

	// A Homebrew install is Homebrew's to update. Replacing the binary in
	// place would leave brew recording the old version.
	if prefix := homebrewPrefix(binaryPath); prefix != "" {
		return updateViaBrew(prefix, currentVersion, latestVersion, release.HTMLURL, opts.Force)
	}

	// Find the right asset for this platform
	asset := findAsset(release)
	if asset == nil {
		return errors.New(errors.ErrExec,
			fmt.Sprintf("No release found for %s/%s", runtime.GOOS, runtime.GOARCH),
			"You can build from source: "+goInstallCommand)
	}

	// Check if we can write to the binary location
	if err := checkWriteAccess(binaryPath); err != nil {
		return errors.WrapWithCode(err, errors.ErrExec,
			fmt.Sprintf("Can't write to %s", filepath.Dir(binaryPath)),
			"Try running with sudo, or reinstall to a writable location.")
	}

	checksum, err := publishedChecksum(release, asset.Name)
	if err != nil {
		return err
	}

	// Download the new version
	fmt.Printf("\nUpdating %s -> %s\n\n", formatVersion(currentVersion), formatVersion(latestVersion))

	downloadProgress := ui.NewInlineProgress("Downloading", os.Stdout)
	downloadProgress.Start()

	archivePath, err := downloadFile(asset.DownloadURL, downloadProgress)
	if err != nil {
		downloadProgress.Fail()
		return errors.WrapWithCode(err, errors.ErrExec,
			"Download failed",
			"Check your internet connection and try again.")
	}
	defer os.Remove(archivePath)
	downloadProgress.Success()

	if err := verifyChecksum(archivePath, asset.Name, checksum); err != nil {
		return err
	}

	// Extract and install
	installSpinner := ui.NewSpinner("Installing")
	installSpinner.Start()

	if err := extractFromTarGz(archivePath, binaryPath); err != nil {
		installSpinner.Fail()
		return errors.WrapWithCode(err, errors.ErrExec,
			"Installation failed",
			"Try reinstalling with: "+goInstallCommand)
	}

	installSpinner.Success()

	// Success message
	printUpdateSuccess(latestVersion, release.HTMLURL)

	return nil
}

// brewCask is the Homebrew cask GoReleaser publishes (.goreleaser.yaml).
const brewCask = "rileyhilliard/tap/rr"

// homebrewPrefix returns the Homebrew prefix when binaryPath (symlinks
// resolved) is the cask's binary, such as /opt/homebrew for
// /opt/homebrew/Caskroom/rr/0.29.0/rr, or "" otherwise.
func homebrewPrefix(binaryPath string) string {
	if i := strings.Index(filepath.ToSlash(binaryPath), "/Caskroom/rr/"); i > 0 {
		return binaryPath[:i]
	}
	return ""
}

// updateViaBrew updates a Homebrew install with brew, so brew's record of
// the installed version stays right. force reinstalls the current version.
func updateViaBrew(prefix, currentVersion, latestVersion, releaseURL string, force bool) error {
	brew := filepath.Join(prefix, "bin", "brew")
	args := []string{"upgrade", "--cask", brewCask}
	if force {
		args[0] = "reinstall"
	}
	command := brew + " " + strings.Join(args, " ")

	fmt.Printf("\nUpdating %s -> %s with Homebrew, which installed rr\n\n", formatVersion(currentVersion), formatVersion(latestVersion))

	cmd := exec.Command(brew, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return errors.WrapWithCode(err, errors.ErrExec,
			"Homebrew couldn't update rr",
			"Run it yourself to see what went wrong: "+command)
	}

	// brew exits 0 when its tap doesn't have the release yet (for example
	// with HOMEBREW_NO_AUTO_UPDATE set), so check that it was installed.
	installed := filepath.Join(prefix, "Caskroom", "rr", normalizeVersion(latestVersion))
	if _, err := os.Stat(installed); err != nil {
		return errors.New(errors.ErrExec,
			fmt.Sprintf("Homebrew finished but didn't install %s", formatVersion(latestVersion)),
			"Its tap may not have the release yet. Run 'brew update', then 'rr update'.")
	}

	printUpdateSuccess(latestVersion, releaseURL)
	return nil
}

// checkWriteAccess checks that the binary at path can be replaced, by creating
// a file next to it. The update renames a new file over the binary, so the
// directory's permissions decide. Opening the binary itself for writing would
// fail on Linux while it runs (ETXTBSY).
func checkWriteAccess(path string) error {
	probe, err := os.CreateTemp(filepath.Dir(path), updateTempPattern)
	if err != nil {
		return err
	}
	if err := probe.Close(); err != nil {
		os.Remove(probe.Name())
		return err
	}
	return os.Remove(probe.Name())
}

// checkAndPrintUpdate just checks for updates and prints the result
func checkAndPrintUpdate(currentVersion string) error {
	spinner := ui.NewSpinner("Checking for updates")
	spinner.Start()

	release, err := fetchLatestRelease()
	if err != nil {
		spinner.Fail()
		return errors.WrapWithCode(err, errors.ErrExec,
			"Couldn't check for updates",
			"Make sure you have internet connectivity and try again.")
	}

	spinner.Success()

	if isNewerVersion(currentVersion, release.TagName) {
		printUpdateAvailable(currentVersion, release.TagName, release.HTMLURL)
	} else {
		printUpToDate(currentVersion)
	}

	return nil
}

// printUpToDate prints a friendly message when already on the latest version
func printUpToDate(currentVersion string) {
	fmt.Println()
	successStyle := ui.SuccessStyle()
	mutedStyle := ui.MutedStyle()

	fmt.Printf("%s You're on the latest version (%s)\n",
		successStyle.Render(ui.SymbolComplete),
		formatVersion(currentVersion))
	fmt.Println(mutedStyle.Render("No update needed."))
}

// printUpdateAvailable prints info about an available update
func printUpdateAvailable(currentVersion, latestVersion, releaseURL string) {
	fmt.Println()
	warningStyle := ui.WarningStyle()
	mutedStyle := ui.MutedStyle()

	fmt.Printf("%s Update available: %s -> %s\n",
		warningStyle.Render(ui.SymbolPending),
		formatVersion(currentVersion),
		formatVersion(latestVersion))
	fmt.Println()
	fmt.Println("Run 'rr update' to install the latest version.")
	fmt.Println(mutedStyle.Render("Release notes: " + releaseURL))
}

// printUpdateSuccess prints a success message after updating
func printUpdateSuccess(newVersion, releaseURL string) {
	fmt.Println()
	successStyle := ui.SuccessStyle()
	mutedStyle := ui.MutedStyle()

	fmt.Printf("%s Updated to %s\n",
		successStyle.Render(ui.SymbolComplete),
		formatVersion(newVersion))
	fmt.Println()
	fmt.Println(mutedStyle.Render("Release notes: " + releaseURL))
}

// updateCmd is the cobra command for self-updating
var updateCmd = &cobra.Command{
	Use:   "update",
	Short: "Update rr to the latest version",
	Long: `Check for and install the latest version of rr.

Downloads the appropriate binary for your platform from GitHub releases
and replaces the current binary once the download matches the release's
checksums.txt. Native Windows isn't supported. If Homebrew installed rr, it runs
'brew upgrade --cask rileyhilliard/tap/rr' instead.

Examples:
  rr update              # Update to latest version
  rr update --check      # Just check if update is available
  rr update --force      # Force reinstall even if on latest`,
	RunE: func(cmd *cobra.Command, args []string) error {
		force, _ := cmd.Flags().GetBool("force")
		check, _ := cmd.Flags().GetBool("check")
		return Update(UpdateOptions{
			Force: force,
			Check: check,
		})
	},
}

func init() {
	updateCmd.Flags().Bool("force", false, "force update even if already on latest version")
	updateCmd.Flags().Bool("check", false, "just check for updates, don't install")
	rootCmd.AddCommand(updateCmd)
}
