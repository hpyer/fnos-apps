package clash

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	githubAPIBase      = "https://api.github.com"
	githubDownloadBase = "https://github.com"
	githubRawBase      = "https://raw.githubusercontent.com"
	alphaTag           = "Prerelease-Alpha"
	maxAPIBodyBytes    = 8 * 1024 * 1024
)

var (
	stableTagRe    = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
	digestSHA256Re = regexp.MustCompile(`^sha256:([a-f0-9]{64})$`)
	atomTagRe      = regexp.MustCompile(`<id>tag:github\.com,2008:Repository/\d+/([^<]+)</id>`)
)

// ChannelDef describes an upstream mihomo release channel.
type ChannelDef struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	Repository string `json:"repository,omitempty"`
	Source     string `json:"source,omitempty"`
	License    string `json:"license,omitempty"`
	Tag        string `json:"tag,omitempty"`
	Risk       bool   `json:"risk"`
}

// Channels maps channel IDs to their metadata.
var Channels = map[string]ChannelDef{
	"metacubex-stable": {
		ID:         "metacubex-stable",
		Label:      "稳定版",
		Repository: "MetaCubeX/mihomo",
		Source:     "https://github.com/MetaCubeX/mihomo",
		License:    "GPL-3.0",
		Risk:       false,
	},
	"metacubex-test": {
		ID:         "metacubex-test",
		Label:      "测试版",
		Repository: "MetaCubeX/mihomo",
		Source:     "https://github.com/MetaCubeX/mihomo",
		License:    "GPL-3.0",
		Tag:        alphaTag,
		Risk:       true,
	},
	"smart": {
		ID:         "smart",
		Label:      "Smart版",
		Repository: "vernesong/mihomo",
		Source:     "https://github.com/vernesong/mihomo",
		License:    "GPL-3.0",
		Tag:        alphaTag,
		Risk:       true,
	},
}

// ChannelOrder preserves UI channel ordering.
var ChannelOrder = []string{"metacubex-stable", "metacubex-test", "smart"}

// ChannelConfig looks up a channel definition by ID.
func ChannelConfig(id string) (ChannelDef, error) {
	ch, ok := Channels[id]
	if !ok {
		return ChannelDef{}, fail("未知的 Core 更新渠道", http.StatusBadRequest)
	}
	return ch, nil
}

// GitHubAsset is one release asset from GitHub Releases API.
type GitHubAsset struct {
	Name               string `json:"name"`
	State              string `json:"state"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
	Digest             string `json:"digest"`
}

// GitHubRelease is one release from GitHub Releases API.
type GitHubRelease struct {
	TagName     string        `json:"tag_name"`
	Draft       bool          `json:"draft"`
	Prerelease  bool          `json:"prerelease"`
	PublishedAt string        `json:"published_at"`
	Assets      []GitHubAsset `json:"assets"`
}

// CoreCatalogEntry represents an installable mihomo asset.
type CoreCatalogEntry struct {
	ID           string `json:"id"`
	Channel      string `json:"channel"`
	ChannelLabel string `json:"channelLabel"`
	Version      string `json:"version"`
	Build        string `json:"build"`
	Tag          string `json:"tag"`
	Arch         string `json:"arch"`
	Name         string `json:"name"`
	URL          string `json:"url"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
	Verified     bool   `json:"verified"`
	Fallback     bool   `json:"fallback,omitempty"`
	Prerelease   bool   `json:"prerelease"`
	Risk         bool   `json:"risk"`
	Source       string `json:"source"`
	Repository   string `json:"repository"`
	License      string `json:"license"`
	PublishedAt  string `json:"publishedAt"`
}

// CoreCatalogResult is returned by CoreRepository.Catalog.
type CoreCatalogResult struct {
	Channel  string             `json:"channel"`
	Entries  []CoreCatalogEntry `json:"entries"`
	Fallback bool               `json:"fallback"`
}

func compareCoreVersionsDesc(left, right string) int {
	a := strings.Split(left, ".")
	b := strings.Split(right, ".")
	for i := 0; i < 3; i++ {
		av, bv := 0, 0
		if i < len(a) {
			av, _ = strconv.Atoi(a[i])
		}
		if i < len(b) {
			bv, _ = strconv.Atoi(b[i])
		}
		if av != bv {
			return bv - av
		}
	}
	return 0
}

func buildAssetEntry(ch ChannelDef, asset GitHubAsset, arch, version, tag, commit, publishedAt string, prerelease bool) *CoreCatalogEntry {
	if asset.State != "" && asset.State != "uploaded" {
		return nil
	}
	expectedURL := fmt.Sprintf("%s/%s/releases/download/%s/%s", githubDownloadBase, ch.Repository, tag, asset.Name)
	if asset.BrowserDownloadURL != expectedURL {
		return nil
	}
	if asset.Size <= 0 || asset.Size > MaxCoreDownload {
		return nil
	}
	sha := ""
	if m := digestSHA256Re.FindStringSubmatch(asset.Digest); m != nil {
		sha = m[1]
	}
	idToken := commit
	verStr := ""
	if version != "" {
		verStr = "v" + version
		idToken = verStr
	}
	pub := ""
	if t, err := time.Parse(time.RFC3339, publishedAt); err == nil {
		pub = t.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return &CoreCatalogEntry{
		ID:           fmt.Sprintf("%s-%s-%s", ch.ID, idToken, arch),
		Channel:      ch.ID,
		ChannelLabel: ch.Label,
		Version:      verStr,
		Build:        commit,
		Tag:          tag,
		Arch:         arch,
		Name:         asset.Name,
		URL:          expectedURL,
		SHA256:       sha,
		Size:         asset.Size,
		Verified:     sha != "",
		Prerelease:   prerelease,
		Risk:         ch.Risk,
		Source:       ch.Source,
		Repository:   ch.Repository,
		License:      ch.License,
		PublishedAt:  pub,
	}
}

// ParseRelease extracts arch-specific mihomo assets from a GitHub release object.
func ParseRelease(rel GitHubRelease, channelID string) ([]CoreCatalogEntry, error) {
	ch, err := ChannelConfig(channelID)
	if err != nil {
		return nil, err
	}
	if rel.Draft {
		return nil, nil
	}
	archTokens := [][2]string{{"x86_64", "amd64"}, {"arm64", "arm64"}}
	var entries []CoreCatalogEntry
	if ch.Tag != "" {
		if rel.TagName != ch.Tag {
			return nil, nil
		}
		suffix := "alpha"
		if ch.ID == "smart" {
			suffix = "alpha-smart"
		}
		for _, pair := range archTokens {
			re := regexp.MustCompile(fmt.Sprintf(`^mihomo-linux-%s-%s-([0-9a-f]{7,40})\.gz$`, pair[1], suffix))
			for _, asset := range rel.Assets {
				m := re.FindStringSubmatch(asset.Name)
				if m == nil {
					continue
				}
				if e := buildAssetEntry(ch, asset, pair[0], "", rel.TagName, m[1], rel.PublishedAt, true); e != nil {
					entries = append(entries, *e)
				}
			}
		}
		return entries, nil
	}
	if !stableTagRe.MatchString(rel.TagName) || rel.Prerelease {
		return nil, nil
	}
	version := strings.TrimPrefix(rel.TagName, "v")
	for _, pair := range archTokens {
		var names []string
		if pair[0] == "x86_64" {
			names = []string{
				fmt.Sprintf("mihomo-linux-amd64-compatible-%s.gz", rel.TagName),
				fmt.Sprintf("mihomo-linux-amd64-%s.gz", rel.TagName),
			}
		} else {
			names = []string{fmt.Sprintf("mihomo-linux-%s-%s.gz", pair[1], rel.TagName)}
		}
		var matched *GitHubAsset
		for _, wantName := range names {
			for i := range rel.Assets {
				if rel.Assets[i].Name == wantName {
					matched = &rel.Assets[i]
					break
				}
			}
			if matched != nil {
				break
			}
		}
		if matched == nil {
			continue
		}
		if e := buildAssetEntry(ch, *matched, pair[0], version, rel.TagName, "", rel.PublishedAt, false); e != nil {
			entries = append(entries, *e)
		}
	}
	return entries, nil
}

// CoreRepository queries and downloads mihomo releases with mirror fallback and origin checks.
type CoreRepository struct {
	Fetcher  RequestFunc
	Now      func() int64
	Mirror   func(string) string
	Unmirror func(string) string
}

// NewCoreRepository creates a CoreRepository.
func NewCoreRepository(fetcher RequestFunc, now func() int64, mirror, unmirror func(string) string) *CoreRepository {
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	if mirror == nil {
		mirror = func(u string) string { return u }
	}
	if unmirror == nil {
		unmirror = func(u string) string { return u }
	}
	return &CoreRepository{Fetcher: fetcher, Now: now, Mirror: mirror, Unmirror: unmirror}
}

// Allowed verifies that rawURL is a permitted HTTPS origin/path for channel.
func (r *CoreRepository) Allowed(rawURL string, ch ChannelDef) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return false
	}
	origin := u.Scheme + "://" + u.Host
	if origin == githubAPIBase {
		return strings.HasPrefix(u.Path, "/repos/"+ch.Repository+"/")
	}
	if origin == githubDownloadBase {
		return strings.HasPrefix(u.Path, "/"+ch.Repository+"/releases/download/") ||
			u.Path == "/"+ch.Repository+"/releases.atom" ||
			strings.HasPrefix(u.Path, "/"+ch.Repository+"/releases/expanded_assets/")
	}
	if origin == githubRawBase {
		return strings.HasPrefix(u.Path, "/"+ch.Repository+"/")
	}
	return u.Hostname() == "release-assets.githubusercontent.com" || u.Hostname() == "objects.githubusercontent.com"
}

func (r *CoreRepository) request(ctx context.Context, rawURL string, ch ChannelDef, headers map[string]string, api bool) (*http.Response, error) {
	current := rawURL
	for hop := 0; hop < 6; hop++ {
		if !r.Allowed(current, ch) {
			return nil, fail("下载来源不在允许名单中", http.StatusBadRequest)
		}
		target := r.Mirror(current)
		reqHeaders := map[string]string{
			"accept":     "application/octet-stream",
			"user-agent": "fnos-clash-manager",
		}
		if api {
			reqHeaders["accept"] = "application/vnd.github+json"
		}
		for k, v := range headers {
			reqHeaders[k] = v
		}
		resp, err := r.Fetcher(ctx, target, reqHeaders)
		if err != nil {
			if target == current {
				return nil, err
			}
			resp, err = r.Fetcher(ctx, current, reqHeaders)
			if err != nil {
				return nil, err
			}
		} else if target != current && (resp.StatusCode == 403 || resp.StatusCode == 404 || resp.StatusCode == 429 || resp.StatusCode >= 500) {
			resp.Body.Close()
			resp, err = r.Fetcher(ctx, current, reqHeaders)
			if err != nil {
				return nil, err
			}
		}

		if resp.StatusCode == 301 || resp.StatusCode == 302 || resp.StatusCode == 303 || resp.StatusCode == 307 || resp.StatusCode == 308 {
			loc := resp.Header.Get("Location")
			resp.Body.Close()
			if loc == "" {
				return nil, fail("下载重定向缺少目标地址", http.StatusBadRequest)
			}
			baseU, _ := url.Parse(current)
			nextU, err := baseU.Parse(loc)
			if err != nil {
				return nil, fail("下载重定向目标地址无效", http.StatusBadRequest)
			}
			current = r.Unmirror(nextU.String())
			continue
		}

		if resp.StatusCode == 403 || resp.StatusCode == 429 || resp.Header.Get("X-RateLimit-Remaining") == "0" {
			resetSec, _ := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64)
			resetMs := resetSec * 1000
			wait := 0
			if resetMs > r.Now() {
				wait = int(math.Ceil(float64(resetMs-r.Now()) / 60000.0))
			}
			resp.Body.Close()
			if wait > 0 {
				return nil, fail(fmt.Sprintf("GitHub 请求已限流，约 %d 分钟后再试", wait), http.StatusServiceUnavailable)
			}
			return nil, fail("GitHub 请求已限流，请稍后再试", http.StatusServiceUnavailable)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			status := http.StatusBadGateway
			if resp.StatusCode == http.StatusNotFound {
				status = http.StatusNotFound
			}
			code := resp.StatusCode
			resp.Body.Close()
			return nil, fail(fmt.Sprintf("GitHub 请求失败：HTTP %d", code), status)
		}
		return resp, nil
	}
	return nil, fail("下载重定向次数过多", http.StatusBadRequest)
}

func readLimitedBytes(body io.ReadCloser) ([]byte, error) {
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, maxAPIBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxAPIBodyBytes {
		return nil, fail("版本来源返回的数据过大", http.StatusBadRequest)
	}
	return data, nil
}

func fallbackCatalogEntry(ch ChannelDef, tag, version, arch, name, build string) CoreCatalogEntry {
	idToken := build
	verStr := ""
	if version != "" {
		verStr = "v" + version
		idToken = verStr
	}
	return CoreCatalogEntry{
		ID:           fmt.Sprintf("%s-%s-%s", ch.ID, idToken, arch),
		Channel:      ch.ID,
		ChannelLabel: ch.Label,
		Version:      verStr,
		Build:        build,
		Tag:          tag,
		Arch:         arch,
		Name:         name,
		URL:          fmt.Sprintf("%s/%s/releases/download/%s/%s", githubDownloadBase, ch.Repository, tag, name),
		Verified:     false,
		Fallback:     true,
		Prerelease:   ch.Tag != "",
		Risk:         ch.Risk,
		Source:       ch.Source,
		Repository:   ch.Repository,
		License:      ch.License,
	}
}

func (r *CoreRepository) fallbackCatalog(ctx context.Context, channelID string) (CoreCatalogResult, error) {
	ch, err := ChannelConfig(channelID)
	if err != nil {
		return CoreCatalogResult{}, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	archTokens := [][2]string{{"x86_64", "amd64"}, {"arm64", "arm64"}}

	if ch.Tag != "" {
		resp, err := r.request(reqCtx, fmt.Sprintf("%s/%s/releases/expanded_assets/%s", githubDownloadBase, ch.Repository, ch.Tag), ch, map[string]string{"accept": "text/html"}, false)
		if err != nil {
			return CoreCatalogResult{}, err
		}
		raw, err := readLimitedBytes(resp.Body)
		if err != nil {
			return CoreCatalogResult{}, err
		}
		html := string(raw)
		suffix := "alpha"
		if ch.ID == "smart" {
			suffix = "alpha-smart"
		}
		var entries []CoreCatalogEntry
		for _, pair := range archTokens {
			re := regexp.MustCompile(fmt.Sprintf(`mihomo-linux-%s-%s-([0-9a-f]{7,40})\.gz`, pair[1], suffix))
			if m := re.FindStringSubmatch(html); m != nil {
				entries = append(entries, fallbackCatalogEntry(ch, ch.Tag, "", pair[0], m[0], m[1]))
			}
		}
		if len(entries) == 0 {
			return CoreCatalogResult{}, fail("备用版本来源未找到可用资产", http.StatusNotFound)
		}
		return CoreCatalogResult{Channel: channelID, Entries: entries, Fallback: true}, nil
	}

	resp, err := r.request(reqCtx, fmt.Sprintf("%s/%s/releases.atom", githubDownloadBase, ch.Repository), ch, map[string]string{"accept": "application/atom+xml"}, false)
	if err != nil {
		return CoreCatalogResult{}, err
	}
	raw, err := readLimitedBytes(resp.Body)
	if err != nil {
		return CoreCatalogResult{}, err
	}
	matches := atomTagRe.FindAllStringSubmatch(string(raw), -1)
	seen := map[string]bool{}
	var tags []string
	for _, m := range matches {
		tag := m[1]
		if stableTagRe.MatchString(tag) && !seen[tag] {
			seen[tag] = true
			tags = append(tags, tag)
		}
	}
	sort.Slice(tags, func(i, j int) bool {
		return compareCoreVersionsDesc(strings.TrimPrefix(tags[i], "v"), strings.TrimPrefix(tags[j], "v")) < 0
	})
	if len(tags) > 3 {
		tags = tags[:3]
	}
	var entries []CoreCatalogEntry
	for _, tag := range tags {
		ver := strings.TrimPrefix(tag, "v")
		for _, pair := range archTokens {
			name := fmt.Sprintf("mihomo-linux-%s-%s.gz", pair[1], tag)
			if pair[0] == "x86_64" {
				name = fmt.Sprintf("mihomo-linux-amd64-compatible-%s.gz", tag)
			}
			entries = append(entries, fallbackCatalogEntry(ch, tag, ver, pair[0], name, ""))
		}
	}
	if len(entries) == 0 {
		return CoreCatalogResult{}, fail("备用版本来源未找到稳定版本", http.StatusNotFound)
	}
	return CoreCatalogResult{Channel: channelID, Entries: entries, Fallback: true}, nil
}

// Catalog fetches available core releases for channelID, falling back to Atom/HTML when API fails.
func (r *CoreRepository) Catalog(ctx context.Context, channelID string) (CoreCatalogResult, error) {
	ch, err := ChannelConfig(channelID)
	if err != nil {
		return CoreCatalogResult{}, err
	}
	apiURL := fmt.Sprintf("%s/repos/%s/releases?per_page=30", githubAPIBase, ch.Repository)
	if ch.Tag != "" {
		apiURL = fmt.Sprintf("%s/repos/%s/releases/tags/%s", githubAPIBase, ch.Repository, ch.Tag)
	}
	apiCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var apiErr error
	resp, err := r.request(apiCtx, apiURL, ch, nil, true)
	if err != nil {
		apiErr = err
	} else {
		raw, readErr := readLimitedBytes(resp.Body)
		if readErr != nil {
			apiErr = readErr
		} else {
			var releases []GitHubRelease
			if ch.Tag != "" {
				var single GitHubRelease
				if jsonErr := json.Unmarshal(raw, &single); jsonErr != nil {
					apiErr = jsonErr
				} else {
					releases = []GitHubRelease{single}
				}
			} else {
				if jsonErr := json.Unmarshal(raw, &releases); jsonErr != nil {
					apiErr = jsonErr
				}
			}
			if apiErr == nil {
				var entries []CoreCatalogEntry
				for _, rel := range releases {
					parsed, _ := ParseRelease(rel, channelID)
					entries = append(entries, parsed...)
				}
				if len(entries) == 0 {
					apiErr = fail("该渠道没有找到当前架构可安装的版本，请稍后再试", http.StatusNotFound)
				} else {
					return sortedCatalog(channelID, entries, false), nil
				}
			}
		}
	}

	if fb, fbErr := r.fallbackCatalog(ctx, channelID); fbErr == nil {
		return sortedCatalog(channelID, fb.Entries, true), nil
	}
	var appErr *AppError
	if errors.As(apiErr, &appErr) {
		return CoreCatalogResult{}, apiErr
	}
	msg := "未知错误"
	if apiErr != nil {
		msg = apiErr.Error()
	}
	return CoreCatalogResult{}, fail("版本查询失败："+msg, http.StatusBadGateway)
}

func sortedCatalog(channelID string, entries []CoreCatalogEntry, fallback bool) CoreCatalogResult {
	byArch := map[string][]CoreCatalogEntry{"x86_64": {}, "arm64": {}}
	for _, e := range entries {
		if _, ok := byArch[e.Arch]; ok {
			byArch[e.Arch] = append(byArch[e.Arch], e)
		}
	}
	for arch, list := range byArch {
		sort.Slice(list, func(i, j int) bool {
			if list[i].Version != "" && list[j].Version != "" {
				return compareCoreVersionsDesc(strings.TrimPrefix(list[i].Version, "v"), strings.TrimPrefix(list[j].Version, "v")) < 0
			}
			return list[i].Build > list[j].Build
		})
		if len(list) > 3 {
			list = list[:3]
		}
		byArch[arch] = list
	}
	combined := make([]CoreCatalogEntry, 0, len(byArch["x86_64"])+len(byArch["arm64"]))
	combined = append(combined, byArch["x86_64"]...)
	combined = append(combined, byArch["arm64"]...)
	return CoreCatalogResult{Channel: channelID, Fallback: fallback, Entries: combined}
}

// Download downloads a verified release asset enforcing pinned SHA-256 and exact size.
func (r *CoreRepository) Download(ctx context.Context, entry CoreCatalogEntry, destination string, progress func(received, total int64)) error {
	ch, err := ChannelConfig(entry.Channel)
	if err != nil {
		return err
	}
	if entry.Repository != ch.Repository || (entry.Arch != "x86_64" && entry.Arch != "arm64") {
		return fail("下载元数据与渠道不匹配", http.StatusBadRequest)
	}
	if !sha256Hex64Re.MatchString(entry.SHA256) || entry.Size <= 0 {
		return fail("该版本没有可信的 SHA256，暂不支持安装", http.StatusBadRequest)
	}
	if !r.Allowed(entry.URL, ch) {
		return fail("版本下载地址不在允许名单中", http.StatusBadRequest)
	}
	_, err = DownloadVerified(ctx, VerifiedDownloadOptions{
		URL:         entry.URL,
		Destination: destination,
		SHA256:      entry.SHA256,
		Size:        entry.Size,
		Label:       "Core",
		Progress:    progress,
		Request: func(rCtx context.Context, u string, h map[string]string) (*http.Response, error) {
			return r.request(rCtx, u, ch, h, false)
		},
	})
	return err
}

// DownloadUnverified downloads a fallback release asset without a pinned SHA-256.
func (r *CoreRepository) DownloadUnverified(ctx context.Context, entry CoreCatalogEntry, destination string, progress func(received, total int64)) (UnverifiedDownloadResult, error) {
	ch, err := ChannelConfig(entry.Channel)
	if err != nil {
		return UnverifiedDownloadResult{}, err
	}
	if entry.Repository != ch.Repository || (entry.Arch != "x86_64" && entry.Arch != "arm64") {
		return UnverifiedDownloadResult{}, fail("下载元数据与渠道不匹配", http.StatusBadRequest)
	}
	if !r.Allowed(entry.URL, ch) {
		return UnverifiedDownloadResult{}, fail("版本下载地址不在允许名单中", http.StatusBadRequest)
	}
	return DownloadUnverified(ctx, entry.URL, destination, func(rCtx context.Context, u string, h map[string]string) (*http.Response, error) {
		return r.request(rCtx, u, ch, h, false)
	}, progress, "Core", MaxCoreDownload, 10*time.Minute)
}
