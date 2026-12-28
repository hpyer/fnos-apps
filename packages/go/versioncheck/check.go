package versioncheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	repoPattern     = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)
	filePrefPattern = regexp.MustCompile(`^[\w.-]+$`)
	versionLineRe   = regexp.MustCompile(`(?m)^version\s*=\s*(\d+\.\d+\.\d+)\s*$`)
	semverRe        = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	tagSuffixRe     = regexp.MustCompile(`^(\d+\.\d+\.\d+)(?:-r\d+)?$`)
)

// Asset represents a GitHub release asset.
type Asset struct {
	Name               string `json:"name"`
	State              string `json:"state"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// Release represents a GitHub release record.
type Release struct {
	TagName    string  `json:"tag_name"`
	Draft      bool    `json:"draft"`
	Prerelease bool    `json:"prerelease"`
	Assets     []Asset `json:"assets"`
}

// Update represents an available FPK update.
type Update struct {
	Version string `json:"version"`
	URL     string `json:"url"`
}

// Result is the API payload returned by the GitHub release update check.
type Result struct {
	Update *Update `json:"update"`
}

// Options configures GitHub release matching for an fnOS application.
type Options struct {
	Repository string
	TagPrefix  string
	FilePrefix string
	Version    string
	Arch       string
}

type sourceMeta struct {
	releasesURL    string
	downloadPrefix string
	tagStart       string
}

func resolveSource(opts Options) (sourceMeta, error) {
	if !repoPattern.MatchString(opts.Repository) {
		return sourceMeta{}, errors.New("invalid GitHub repository")
	}
	if opts.TagPrefix == "" || !filePrefPattern.MatchString(opts.FilePrefix) {
		return sourceMeta{}, errors.New("invalid release tag or file prefix")
	}
	parts := strings.SplitN(opts.Repository, "/", 2)
	owner, repo := parts[0], parts[1]
	return sourceMeta{
		releasesURL:    fmt.Sprintf("https://api.github.com/repos/%s/%s/releases?per_page=100", owner, repo),
		downloadPrefix: fmt.Sprintf("https://github.com/%s/%s/releases/download/", owner, repo),
		tagStart:       opts.TagPrefix + "/v",
	}, nil
}

// ReadAppVersion reads the first valid `version = x.y.z` from the candidate files.
func ReadAppVersion(paths ...string) (string, error) {
	for _, p := range paths {
		if p == "" {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return "", err
		}
		if match := versionLineRe.FindSubmatch(data); match != nil {
			return string(match[1]), nil
		}
	}
	return "", errors.New("无法读取应用版本")
}

// CompareVersions compares two x.y.z semantic version strings.
func CompareVersions(left, right string) (int, error) {
	if !semverRe.MatchString(left) || !semverRe.MatchString(right) {
		return 0, errors.New("invalid application version")
	}
	lp := strings.Split(left, ".")
	rp := strings.Split(right, ".")
	for i := 0; i < 3; i++ {
		lv, _ := strconv.Atoi(lp[i])
		rv, _ := strconv.Atoi(rp[i])
		if lv < rv {
			return -1, nil
		}
		if lv > rv {
			return 1, nil
		}
	}
	return 0, nil
}

func normalizeArch(arch string) string {
	switch arch {
	case "amd64", "x64", "x86":
		return "x86"
	case "arm64", "arm":
		return "arm"
	default:
		return ""
	}
}

// SelectUpdate picks the newest uploaded FPK asset matching the application and architecture.
func SelectUpdate(releases []Release, opts Options) (*Update, error) {
	meta, err := resolveSource(opts)
	if err != nil {
		return nil, err
	}
	arch := normalizeArch(opts.Arch)
	if arch == "" {
		return nil, nil
	}
	var newest *Update
	for _, rel := range releases {
		if rel.Draft || rel.Prerelease {
			continue
		}
		if !strings.HasPrefix(rel.TagName, meta.tagStart) {
			continue
		}
		m := tagSuffixRe.FindStringSubmatch(strings.TrimPrefix(rel.TagName, meta.tagStart))
		if m == nil {
			continue
		}
		ver := m[1]
		cmp, err := CompareVersions(ver, opts.Version)
		if err != nil {
			return nil, err
		}
		if cmp <= 0 {
			continue
		}
		assetName := fmt.Sprintf("%s_v%s_%s.fpk", opts.FilePrefix, ver, arch)
		var matched *Asset
		for i := range rel.Assets {
			a := &rel.Assets[i]
			if a.Name == assetName && a.State == "uploaded" && strings.HasPrefix(a.BrowserDownloadURL, meta.downloadPrefix) {
				matched = a
				break
			}
		}
		if matched == nil {
			continue
		}
		if newest == nil {
			newest = &Update{Version: ver, URL: matched.BrowserDownloadURL}
			continue
		}
		cmpNewest, err := CompareVersions(ver, newest.Version)
		if err != nil {
			return nil, err
		}
		if cmpNewest > 0 {
			newest = &Update{Version: ver, URL: matched.BrowserDownloadURL}
		}
	}
	return newest, nil
}

// GitHubReleaseSource queries GitHub Releases API for application updates.
type GitHubReleaseSource struct {
	Options Options
	Client  *http.Client
}

// NewGitHubReleaseSource builds a GitHubReleaseSource with default architecture and HTTP client.
func NewGitHubReleaseSource(opts Options) *GitHubReleaseSource {
	if opts.Arch == "" {
		opts.Arch = runtime.GOARCH
	}
	return &GitHubReleaseSource{
		Options: opts,
		Client:  &http.Client{Timeout: 10 * time.Second},
	}
}

// Check queries up to 5 pages of GitHub releases and returns the newest matching update.
func (s *GitHubReleaseSource) Check(ctx context.Context) (Result, error) {
	meta, err := resolveSource(s.Options)
	if err != nil {
		return Result{}, err
	}
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	var releases []Release
	for page := 1; page <= 5; page++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s&page=%d", meta.releasesURL, page), nil)
		if err != nil {
			return Result{}, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "fnos-version-check")
		resp, err := client.Do(req)
		if err != nil {
			return Result{}, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
		resp.Body.Close()
		if readErr != nil {
			return Result{}, readErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return Result{}, fmt.Errorf("GitHub Releases 请求失败：%d", resp.StatusCode)
		}
		var batch []Release
		if err := json.Unmarshal(body, &batch); err != nil {
			return Result{}, errors.New("GitHub Releases 响应无效")
		}
		releases = append(releases, batch...)
		if len(batch) < 100 {
			break
		}
	}
	update, err := SelectUpdate(releases, s.Options)
	if err != nil {
		return Result{}, err
	}
	return Result{Update: update}, nil
}

type cacheEntry[R any] struct {
	value R
	at    time.Time
}

type pendingCall[R any] struct {
	done  chan struct{}
	value R
	err   error
}

// Checker caches and deduplicates concurrent update checks keyed by K.
type Checker[K comparable, R any] struct {
	fn       func(context.Context, K) (R, error)
	cacheTTL time.Duration
	now      func() time.Time

	mu      sync.Mutex
	cached  map[K]cacheEntry[R]
	pending map[K]*pendingCall[R]
}

// NewChecker creates a Checker with an optional cache TTL.
func NewChecker[K comparable, R any](fn func(context.Context, K) (R, error), cacheTTL time.Duration) *Checker[K, R] {
	return &Checker[K, R]{
		fn:       fn,
		cacheTTL: cacheTTL,
		now:      time.Now,
		cached:   make(map[K]cacheEntry[R]),
		pending:  make(map[K]*pendingCall[R]),
	}
}

// Check returns a cached result when fresh, or performs a deduplicated lookup.
func (c *Checker[K, R]) Check(ctx context.Context, key K) (R, error) {
	return c.check(ctx, key, false)
}

// CheckNow bypasses the cache while still deduplicating concurrent in-flight requests.
func (c *Checker[K, R]) CheckNow(ctx context.Context, key K) (R, error) {
	return c.check(ctx, key, true)
}

func (c *Checker[K, R]) check(ctx context.Context, key K, fresh bool) (R, error) {
	c.mu.Lock()
	if !fresh && c.cacheTTL > 0 {
		if entry, ok := c.cached[key]; ok && c.now().Sub(entry.at) < c.cacheTTL {
			c.mu.Unlock()
			return entry.value, nil
		}
	}
	if call, ok := c.pending[key]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.value, call.err
		case <-ctx.Done():
			var zero R
			return zero, ctx.Err()
		}
	}
	call := &pendingCall[R]{done: make(chan struct{})}
	c.pending[key] = call
	c.mu.Unlock()

	value, err := c.fn(ctx, key)

	c.mu.Lock()
	if err == nil {
		c.cached[key] = cacheEntry[R]{value: value, at: c.now()}
	}
	call.value = value
	call.err = err
	close(call.done)
	delete(c.pending, key)
	c.mu.Unlock()

	return value, err
}
