package services

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/techasit5415/microbase/internal/config"
)

const updaterGitHubRepo = "techasit5415/microbase"

type cachedUpdateEntry struct {
	result    *UpdateCheckResult
	fetchedAt time.Time
}

var (
	updateCacheMu sync.Mutex
	updateCache   = map[string]cachedUpdateEntry{}
)

const updateCacheTTL = 5 * time.Minute

type ghReleasePayload struct {
	TagName     string `json:"tag_name"`
	HTMLURL     string `json:"html_url"`
	PublishedAt string `json:"published_at"`
	Body        string `json:"body"`
	Assets      []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

// UpdateCheckResult describes available release metadata and host compatibility.
type UpdateCheckResult struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	UpdateAvailable bool   `json:"update_available"`
	AssetName       string `json:"asset_name"`
	AssetURL        string `json:"-"`
	ChecksumURL     string `json:"-"`
	SignatureURL    string `json:"-"`
	HasChecksum     bool   `json:"has_checksum"`
	ReleaseURL      string `json:"release_url"`
	PublishedAt     string `json:"published_at,omitempty"`
	ReleaseNotes    string `json:"release_notes,omitempty"`
	OS              string `json:"os"`
	Arch            string `json:"arch"`
	ExecutablePath  string `json:"executable_path,omitempty"`
	Writable        bool   `json:"writable"`
}

// UpdateApplyResult reports the outcome of a real update or a dry-run verification.
type UpdateApplyResult struct {
	DryRun          bool     `json:"dry_run"`
	Updated         bool     `json:"updated"`
	RequiresRestart bool     `json:"requires_restart"`
	CurrentVersion  string   `json:"current_version"`
	TargetVersion   string   `json:"target_version"`
	AssetName       string   `json:"asset_name"`
	SHA256          string   `json:"sha256"`
	BinarySize      int      `json:"binary_size"`
	ExecutablePath  string   `json:"executable_path,omitempty"`
	Writable        bool     `json:"writable"`
	Restarting      bool     `json:"restarting,omitempty"`
	Steps           []string `json:"steps"`
}

func checkExecutableWritable() (string, bool) {
	exePath, err := os.Executable()
	if err != nil {
		return "", false
	}
	if eval, evalErr := filepath.EvalSymlinks(exePath); evalErr == nil {
		exePath = eval
	}
	probe := exePath + ".mb_write_probe"
	f, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return exePath, false
	}
	_ = f.Close()
	_ = os.Remove(probe)
	return exePath, true
}

// CheckForUpdate queries GitHub Releases for the latest (or targetTag) release (bypassing cache).
func CheckForUpdate(ctx context.Context, targetTag string) (*UpdateCheckResult, error) {
	return CheckForUpdateCached(ctx, targetTag, true)
}

// CheckForUpdateCached queries GitHub Releases with a 5-minute in-memory cache unless force is true.
// If api.github.com returns HTTP 403/429 (unauthenticated rate limit), it falls back to resolving
// the release tag via github.com/releases/latest redirect (which is not API-rate-limited).
func CheckForUpdateCached(ctx context.Context, targetTag string, force bool) (*UpdateCheckResult, error) {
	tag := strings.TrimSpace(targetTag)
	if tag != "" && !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	cacheKey := tag
	if !force {
		updateCacheMu.Lock()
		if entry, ok := updateCache[cacheKey]; ok && time.Since(entry.fetchedAt) < updateCacheTTL {
			resCopy := *entry.result
			updateCacheMu.Unlock()
			return &resCopy, nil
		}
		updateCacheMu.Unlock()
	}

	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", updaterGitHubRepo)
	if tag != "" {
		apiURL = fmt.Sprintf("https://api.github.com/repos/%s/releases/tags/%s", updaterGitHubRepo, url.PathEscape(tag))
	}

	client := &http.Client{Timeout: 20 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "microbase/"+config.Version)
	if ghToken := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); ghToken != "" {
		req.Header.Set("Authorization", "Bearer "+ghToken)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to query GitHub releases: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		res, fbErr := resolveReleaseViaWebFallback(ctx, tag)
		if fbErr != nil {
			return nil, fmt.Errorf("GitHub API rate-limited (HTTP %d) and web fallback failed: %w", resp.StatusCode, fbErr)
		}
		storeUpdateCache(cacheKey, res)
		return res, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub releases returned HTTP %d for %s", resp.StatusCode, apiURL)
	}

	var rel ghReleasePayload
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		return nil, fmt.Errorf("decode release metadata: %w", err)
	}

	goos := runtime.GOOS
	goarch := runtime.GOARCH
	var assetURL, assetName, checksumURL, signatureURL string
	for _, a := range rel.Assets {
		lower := strings.ToLower(a.Name)
		if strings.Contains(lower, "checksum") && strings.HasSuffix(lower, ".sig") {
			signatureURL = a.BrowserDownloadURL
			continue
		}
		if strings.Contains(lower, "checksum") {
			checksumURL = a.BrowserDownloadURL
			continue
		}
		if assetURL == "" && strings.Contains(lower, goos) && strings.Contains(lower, goarch) && !strings.HasSuffix(lower, ".sha256") && !strings.HasSuffix(lower, ".sig") {
			assetURL = a.BrowserDownloadURL
			assetName = a.Name
		}
	}

	exePath, writable := checkExecutableWritable()
	notes := strings.TrimSpace(rel.Body)
	if len(notes) > 2000 {
		notes = notes[:2000] + "..."
	}

	res := &UpdateCheckResult{
		CurrentVersion:  config.Version,
		LatestVersion:   rel.TagName,
		UpdateAvailable: CompareSemver(rel.TagName, config.Version) > 0,
		AssetName:       assetName,
		AssetURL:        assetURL,
		ChecksumURL:     checksumURL,
		SignatureURL:    signatureURL,
		HasChecksum:     checksumURL != "",
		ReleaseURL:      rel.HTMLURL,
		PublishedAt:     rel.PublishedAt,
		ReleaseNotes:    notes,
		OS:              goos,
		Arch:            goarch,
		ExecutablePath:  exePath,
		Writable:        writable,
	}
	storeUpdateCache(cacheKey, res)
	return res, nil
}

func storeUpdateCache(key string, res *UpdateCheckResult) {
	if res == nil {
		return
	}
	resCopy := *res
	updateCacheMu.Lock()
	updateCache[key] = cachedUpdateEntry{result: &resCopy, fetchedAt: time.Now()}
	updateCacheMu.Unlock()
}

func resolveReleaseViaWebFallback(ctx context.Context, explicitTag string) (*UpdateCheckResult, error) {
	tag := strings.TrimSpace(explicitTag)
	if tag == "" {
		noRedirectClient := &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		latestWebURL := fmt.Sprintf("https://github.com/%s/releases/latest", updaterGitHubRepo)
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, latestWebURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "microbase/"+config.Version)
		resp, err := noRedirectClient.Do(req)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
		loc := strings.TrimSpace(resp.Header.Get("Location"))
		idx := strings.LastIndex(loc, "/tag/")
		if idx == -1 {
			return nil, fmt.Errorf("could not parse latest release tag from redirect %q (HTTP %d)", loc, resp.StatusCode)
		}
		tag = strings.TrimSpace(loc[idx+len("/tag/"):])
		if q := strings.IndexAny(tag, "?#"); q != -1 {
			tag = tag[:q]
		}
	}
	if tag == "" {
		return nil, fmt.Errorf("resolved empty release tag")
	}

	goos := runtime.GOOS
	goarch := runtime.GOARCH
	archLabel := goarch
	if goos == "linux" && goarch == "arm" {
		archLabel = "armv7"
	}
	ver := strings.TrimPrefix(tag, "v")
	assetName := fmt.Sprintf("microbase_%s_%s_%s.zip", ver, goos, archLabel)
	baseDownload := fmt.Sprintf("https://github.com/%s/releases/download/%s", updaterGitHubRepo, url.PathEscape(tag))
	exePath, writable := checkExecutableWritable()

	return &UpdateCheckResult{
		CurrentVersion:  config.Version,
		LatestVersion:   tag,
		UpdateAvailable: CompareSemver(tag, config.Version) > 0,
		AssetName:       assetName,
		AssetURL:        baseDownload + "/" + assetName,
		ChecksumURL:     baseDownload + "/checksums.txt",
		SignatureURL:    baseDownload + "/checksums.txt.sig",
		HasChecksum:     true,
		ReleaseURL:      fmt.Sprintf("https://github.com/%s/releases/tag/%s", updaterGitHubRepo, url.PathEscape(tag)),
		OS:              goos,
		Arch:            goarch,
		ExecutablePath:  exePath,
		Writable:        writable,
	}, nil
}

// ApplyUpdate downloads the release asset, verifies its SHA-256 against checksums.txt (fail-closed),
// validates the extracted executable header, and either reports dry-run results or performs an atomic binary swap.
func ApplyUpdate(ctx context.Context, targetTag string, dryRun bool) (*UpdateApplyResult, error) {
	info, err := CheckForUpdate(ctx, targetTag)
	if err != nil {
		return nil, err
	}
	steps := []string{
		fmt.Sprintf("Resolved release %s (current: %s)", info.LatestVersion, info.CurrentVersion),
	}

	if strings.TrimSpace(targetTag) == "" && !info.UpdateAvailable && !dryRun {
		return &UpdateApplyResult{
			DryRun:          false,
			Updated:         false,
			RequiresRestart: false,
			CurrentVersion:  info.CurrentVersion,
			TargetVersion:   info.LatestVersion,
			AssetName:       info.AssetName,
			ExecutablePath:  info.ExecutablePath,
			Writable:        info.Writable,
			Steps:           append(steps, "Already up to date; no binary replacement needed"),
		}, nil
	}
	if info.AssetURL == "" {
		return nil, fmt.Errorf("no prebuilt asset found in release %s for %s/%s", info.LatestVersion, info.OS, info.Arch)
	}
	if info.ChecksumURL == "" {
		return nil, fmt.Errorf("release %s does not publish checksums.txt; refusing unverified binary update", info.LatestVersion)
	}
	steps = append(steps, fmt.Sprintf("Matched asset %s for %s/%s", info.AssetName, info.OS, info.Arch))

	const maxUpdateBytes = 256 << 20
	dlReq, err := http.NewRequestWithContext(ctx, http.MethodGet, info.AssetURL, nil)
	if err != nil {
		return nil, err
	}
	dlReq.Header.Set("User-Agent", "microbase/"+config.Version)
	dlResp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(dlReq)
	if err != nil {
		return nil, fmt.Errorf("download failed: %w", err)
	}
	defer dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download returned HTTP %d", dlResp.StatusCode)
	}
	archiveBytes, err := io.ReadAll(io.LimitReader(dlResp.Body, maxUpdateBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read download: %w", err)
	}
	if int64(len(archiveBytes)) > maxUpdateBytes {
		return nil, fmt.Errorf("downloaded asset %s exceeds 256MB safety limit", info.AssetName)
	}
	sum := sha256.Sum256(archiveBytes)
	actualSHA := hex.EncodeToString(sum[:])
	steps = append(steps, fmt.Sprintf("Downloaded archive (%d bytes)", len(archiveBytes)))

	csReq, err := http.NewRequestWithContext(ctx, http.MethodGet, info.ChecksumURL, nil)
	if err != nil {
		return nil, err
	}
	csReq.Header.Set("User-Agent", "microbase/"+config.Version)
	csResp, err := (&http.Client{Timeout: 30 * time.Second}).Do(csReq)
	if err != nil {
		return nil, fmt.Errorf("download checksums.txt failed: %w", err)
	}
	defer csResp.Body.Close()
	if csResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("checksums.txt returned HTTP %d", csResp.StatusCode)
	}
	csBytes, err := io.ReadAll(io.LimitReader(csResp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read checksums.txt failed: %w", err)
	}

	verified := false
	for _, line := range strings.Split(string(csBytes), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.TrimPrefix(fields[1], "*") == info.AssetName {
			if !strings.EqualFold(fields[0], actualSHA) {
				return nil, fmt.Errorf("checksum mismatch for %s (want %s, got %s)", info.AssetName, fields[0], actualSHA)
			}
			verified = true
			break
		}
	}
	if !verified {
		return nil, fmt.Errorf("asset %q not found in checksums.txt; refusing unverified binary update", info.AssetName)
	}
	steps = append(steps, fmt.Sprintf("Verified SHA-256 checksum (%s...)", actualSHA[:16]))

	if pubKey, keyErr := configuredUpdatePublicKey(); keyErr != nil {
		return nil, keyErr
	} else if len(pubKey) == ed25519.PublicKeySize {
		if info.SignatureURL == "" {
			return nil, fmt.Errorf("release %s is missing checksums.txt.sig required by UPDATE_SIGNING_PUBLIC_KEY", info.LatestVersion)
		}
		sigReq, sErr := http.NewRequestWithContext(ctx, http.MethodGet, info.SignatureURL, nil)
		if sErr != nil {
			return nil, sErr
		}
		sigReq.Header.Set("User-Agent", "microbase/"+config.Version)
		sigResp, sErr := (&http.Client{Timeout: 30 * time.Second}).Do(sigReq)
		if sErr != nil {
			return nil, fmt.Errorf("download checksums.txt.sig failed: %w", sErr)
		}
		defer sigResp.Body.Close()
		if sigResp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("checksums.txt.sig returned HTTP %d", sigResp.StatusCode)
		}
		sigRaw, _ := io.ReadAll(io.LimitReader(sigResp.Body, 4096))
		if err := VerifyEd25519ChecksumSignature(pubKey, csBytes, strings.TrimSpace(string(sigRaw))); err != nil {
			return nil, err
		}
		steps = append(steps, "Verified Ed25519 code signature on checksums.txt")
	}

	binBytes, err := extractUpdateBinary(info.AssetName, archiveBytes)
	if err != nil {
		return nil, err
	}
	if !looksLikeExecutable(binBytes) {
		return nil, fmt.Errorf("downloaded payload from %s is not a valid executable binary", info.AssetName)
	}
	steps = append(steps, fmt.Sprintf("Validated extracted executable binary (%d bytes)", len(binBytes)))

	if dryRun {
		if info.Writable {
			steps = append(steps, fmt.Sprintf("Verified write permission at %s (dry-run: binary NOT modified)", info.ExecutablePath))
		} else {
			steps = append(steps, fmt.Sprintf("WARNING: %s is not writable by current user (use Docker image update or sudo microbase update)", info.ExecutablePath))
		}
		return &UpdateApplyResult{
			DryRun:          true,
			Updated:         false,
			RequiresRestart: false,
			CurrentVersion:  info.CurrentVersion,
			TargetVersion:   info.LatestVersion,
			AssetName:       info.AssetName,
			SHA256:          actualSHA,
			BinarySize:      len(binBytes),
			ExecutablePath:  info.ExecutablePath,
			Writable:        info.Writable,
			Steps:           steps,
		}, nil
	}

	if !info.Writable || info.ExecutablePath == "" {
		return nil, fmt.Errorf("cannot replace binary at %q: directory/executable is not writable (if running in Docker, pull the new image instead)", info.ExecutablePath)
	}

	exePath := info.ExecutablePath
	tmpPath := exePath + ".new"
	if err := os.WriteFile(tmpPath, binBytes, 0o755); err != nil {
		return nil, fmt.Errorf("write temp binary: %w", err)
	}
	if runtime.GOOS == "windows" {
		oldPath := exePath + ".old"
		_ = os.Remove(oldPath)
		if err := os.Rename(exePath, oldPath); err != nil {
			_ = os.Remove(tmpPath)
			return nil, fmt.Errorf("move running windows binary aside: %w", err)
		}
		if err := os.Rename(tmpPath, exePath); err != nil {
			_ = os.Rename(oldPath, exePath)
			_ = os.Remove(tmpPath)
			return nil, fmt.Errorf("replace windows binary failed: %w", err)
		}
	} else {
		if err := os.Rename(tmpPath, exePath); err != nil {
			_ = os.Remove(tmpPath)
			return nil, fmt.Errorf("atomic replace failed: %w", err)
		}
	}
	steps = append(steps, fmt.Sprintf("Atomically replaced %s — restart Microbase to activate %s", exePath, info.LatestVersion))

	return &UpdateApplyResult{
		DryRun:          false,
		Updated:         true,
		RequiresRestart: true,
		CurrentVersion:  info.CurrentVersion,
		TargetVersion:   info.LatestVersion,
		AssetName:       info.AssetName,
		SHA256:          actualSHA,
		BinarySize:      len(binBytes),
		ExecutablePath:  exePath,
		Writable:        true,
		Steps:           steps,
	}, nil
}

func extractUpdateBinary(assetName string, data []byte) ([]byte, error) {
	lower := strings.ToLower(assetName)
	wantBase := "microbase"
	if runtime.GOOS == "windows" {
		wantBase = "microbase.exe"
	}
	const maxExtractedBinaryBytes = 256 << 20

	if strings.HasSuffix(lower, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, fmt.Errorf("open zip %s: %w", assetName, err)
		}
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			base := strings.ToLower(filepath.Base(f.Name))
			if base == wantBase || (runtime.GOOS != "windows" && (base == "microbase" || base == "server")) {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				out, rErr := io.ReadAll(io.LimitReader(rc, maxExtractedBinaryBytes+1))
				if rErr != nil {
					return nil, rErr
				}
				if int64(len(out)) > maxExtractedBinaryBytes {
					return nil, fmt.Errorf("extracted binary %q exceeds 256MB safety limit", wantBase)
				}
				return out, nil
			}
		}
		return nil, fmt.Errorf("binary %q not found inside %s", wantBase, assetName)
	}

	if strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz") {
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("open gzip %s: %w", assetName, err)
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			base := strings.ToLower(filepath.Base(hdr.Name))
			if base == wantBase || (runtime.GOOS != "windows" && (base == "microbase" || base == "server")) {
				out, rErr := io.ReadAll(io.LimitReader(tr, maxExtractedBinaryBytes+1))
				if rErr != nil {
					return nil, rErr
				}
				if int64(len(out)) > maxExtractedBinaryBytes {
					return nil, fmt.Errorf("extracted binary %q exceeds 256MB safety limit", wantBase)
				}
				return out, nil
			}
		}
		return nil, fmt.Errorf("binary %q not found inside %s", wantBase, assetName)
	}

	return data, nil
}

func looksLikeExecutable(b []byte) bool {
	if len(b) < 4 {
		return false
	}
	if bytes.Equal(b[:4], []byte{0x7f, 'E', 'L', 'F'}) {
		return true
	}
	if b[0] == 'M' && b[1] == 'Z' {
		return true
	}
	if (b[0] == 0xcf && b[1] == 0xfa && b[2] == 0xed && b[3] == 0xfe) ||
		(b[0] == 0xfe && b[1] == 0xed && b[2] == 0xfa && b[3] == 0xcf) ||
		(b[0] == 0xca && b[1] == 0xfe && b[2] == 0xba && b[3] == 0xbe) {
		return true
	}
	return false
}

// UpdateSigningPublicKeyHex can be injected via -ldflags="-X ...UpdateSigningPublicKeyHex=<64-hex>" or UPDATE_SIGNING_PUBLIC_KEY env var.
var UpdateSigningPublicKeyHex = ""

func configuredUpdatePublicKey() (ed25519.PublicKey, error) {
	raw := strings.TrimSpace(os.Getenv("UPDATE_SIGNING_PUBLIC_KEY"))
	if raw == "" {
		raw = strings.TrimSpace(UpdateSigningPublicKeyHex)
	}
	if raw == "" {
		return nil, nil
	}
	b, err := decodeHexOrBase64(raw)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid UPDATE_SIGNING_PUBLIC_KEY (expected 32-byte Ed25519 public key in hex or base64)")
	}
	return ed25519.PublicKey(b), nil
}

// VerifyEd25519ChecksumSignature verifies a detached Ed25519 signature (hex or base64) over checksums.txt bytes.
func VerifyEd25519ChecksumSignature(pub ed25519.PublicKey, checksumBytes []byte, encodedSig string) error {
	if len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("invalid Ed25519 public key length")
	}
	sig, err := decodeHexOrBase64(strings.TrimSpace(encodedSig))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return fmt.Errorf("invalid Ed25519 signature encoding")
	}
	if !ed25519.Verify(pub, checksumBytes, sig) {
		return fmt.Errorf("Ed25519 signature verification failed for checksums.txt")
	}
	return nil
}

func decodeHexOrBase64(s string) ([]byte, error) {
	if b, err := hex.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// CompareSemver compares two vX.Y.Z tags: returns 1 if a > b, -1 if a < b, 0 if equal.
func CompareSemver(a, b string) int {
	parse := func(s string) [3]int {
		s = strings.TrimPrefix(strings.TrimSpace(s), "v")
		if idx := strings.IndexAny(s, "-+"); idx >= 0 {
			s = s[:idx]
		}
		parts := strings.Split(s, ".")
		var out [3]int
		for i := 0; i < 3 && i < len(parts); i++ {
			out[i], _ = strconv.Atoi(parts[i])
		}
		return out
	}
	va, vb := parse(a), parse(b)
	for i := 0; i < 3; i++ {
		if va[i] > vb[i] {
			return 1
		}
		if va[i] < vb[i] {
			return -1
		}
	}
	return 0
}
