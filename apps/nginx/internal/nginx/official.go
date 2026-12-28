package nginx

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	maxIndexBytes   = 8 * 1024 * 1024
	maxIndexUnzip   = 32 * 1024 * 1024
	maxPackageBytes = 128 * 1024 * 1024
)

var (
	osReleaseLineRe = regexp.MustCompile(`^[A-Z_]+=`)
	debHeaderRe     = regexp.MustCompile(`^[A-Za-z0-9-]+: `)
	debVersionRe    = regexp.MustCompile(`^\d+\.\d+\.\d+(-[^\s]+)?$`)
	debUpstreamRe   = regexp.MustCompile(`^\d+\.\d+\.\d+`)
	debFilenameRe   = regexp.MustCompile(`^pool/nginx/n/nginx/[a-zA-Z0-9._+~%-]+\.deb$`)
	sha256HexRe     = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)
	sha256LowerRe   = regexp.MustCompile(`^[a-f0-9]{64}$`)
	blankLinesRe    = regexp.MustCompile(`\n\s*\n`)
)

var supportedCodenames = map[string]map[string]bool{
	"debian": {"bullseye": true, "bookworm": true, "trixie": true},
	"ubuntu": {"jammy": true, "noble": true, "resolute": true},
}

// DistInfo describes the target Linux distribution and Debian package architecture.
type DistInfo struct {
	Family       string
	Codename     string
	Architecture string
}

// OfficialEntry describes a matched official nginx .deb package.
type OfficialEntry struct {
	Version        string `json:"version"`
	PackageVersion string `json:"packageVersion"`
	Filename       string `json:"filename,omitempty"`
	SHA256         string `json:"sha256,omitempty"`
	Size           int64  `json:"size,omitempty"`
	Channel        string `json:"channel"`
	Distribution   string `json:"distribution"`
	URL            string `json:"url,omitempty"`
}

// Repository abstracts querying and downloading official Nginx packages.
type Repository interface {
	Latest(ctx context.Context, channel string) (OfficialEntry, error)
	Download(ctx context.Context, entry OfficialEntry, target string) error
}

// ChannelName validates that value is "stable" or "mainline".
func ChannelName(value string) (string, error) {
	if value != "stable" && value != "mainline" {
		return "", errors.New("请选择稳定版或主线版")
	}
	return value, nil
}

// Distribution resolves the supported Debian/Ubuntu codename and arch from /etc/os-release.
func Distribution(text, platform, arch string) (DistInfo, error) {
	if platform != "linux" {
		return DistInfo{}, errors.New("官方版本安装仅支持 Linux fnOS")
	}
	values := make(map[string]string)
	for _, line := range strings.Split(text, "\n") {
		if !osReleaseLineRe.MatchString(line) {
			continue
		}
		at := strings.IndexByte(line, '=')
		key := line[:at]
		val := strings.TrimSpace(line[at+1:])
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		values[key] = val
	}
	family := strings.ToLower(values["ID"])
	codename := strings.ToLower(values["VERSION_CODENAME"])
	var architecture string
	switch arch {
	case "amd64", "x64":
		architecture = "amd64"
	case "arm64":
		architecture = "arm64"
	}
	if !supportedCodenames[family][codename] || architecture == "" {
		name := values["PRETTY_NAME"]
		if name == "" {
			name = family
		}
		if name == "" {
			name = "未知"
		}
		return DistInfo{}, fmt.Errorf("当前系统 %s / %s 没有可确认兼容的 Nginx 官方软件包", name, arch)
	}
	return DistInfo{Family: family, Codename: codename, Architecture: architecture}, nil
}

// ParsePackages parses a Debian Packages index and returns the highest nginx version for architecture.
func ParsePackages(source, architecture string) (OfficialEntry, error) {
	blocks := blankLinesRe.Split(source, -1)
	var candidates []OfficialEntry
	for _, block := range blocks {
		fields := make(map[string]string)
		for _, line := range strings.Split(block, "\n") {
			if !debHeaderRe.MatchString(line) {
				continue
			}
			at := strings.Index(line, ": ")
			fields[line[:at]] = line[at+2:]
		}
		if fields["Package"] != "nginx" || fields["Architecture"] != architecture {
			continue
		}
		if !debVersionRe.MatchString(fields["Version"]) || !debFilenameRe.MatchString(fields["Filename"]) || !sha256HexRe.MatchString(fields["SHA256"]) {
			continue
		}
		size, err := strconv.ParseInt(fields["Size"], 10, 64)
		if err != nil || size <= 0 || size > maxPackageBytes {
			continue
		}
		upstream := debUpstreamRe.FindString(fields["Version"])
		candidates = append(candidates, OfficialEntry{
			Version:        upstream,
			PackageVersion: fields["Version"],
			Filename:       fields["Filename"],
			SHA256:         strings.ToLower(fields["SHA256"]),
			Size:           size,
		})
	}
	if len(candidates) == 0 {
		return OfficialEntry{}, errors.New("官方仓库未找到当前架构的 Nginx 软件包")
	}
	sort.Slice(candidates, func(i, j int) bool {
		return compareThreePart(candidates[i].Version, candidates[j].Version) > 0
	})
	return candidates[0], nil
}

func compareThreePart(a, b string) int {
	ap := strings.Split(a, ".")
	bp := strings.Split(b, ".")
	if len(ap) != 3 || len(bp) != 3 {
		return 0
	}
	for i := 0; i < 3; i++ {
		ai, errA := strconv.Atoi(ap[i])
		bi, errB := strconv.Atoi(bp[i])
		if errA != nil || errB != nil {
			return 0
		}
		if ai != bi {
			if ai < bi {
				return -1
			}
			return 1
		}
	}
	return 0
}

// OfficialRepository fetches official nginx.org Debian/Ubuntu packages.
type OfficialRepository struct {
	Client    *http.Client
	OSRelease func() (string, error)
	Platform  string
	Arch      string
}

// NewOfficialRepository creates a repository for the given platform and architecture.
func NewOfficialRepository(platform, arch string) *OfficialRepository {
	if platform == "" {
		platform = runtime.GOOS
	}
	if arch == "" {
		arch = runtime.GOARCH
	}
	return &OfficialRepository{
		Client: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		OSRelease: func() (string, error) {
			data, err := os.ReadFile("/etc/os-release")
			return string(data), err
		},
		Platform: platform,
		Arch:     arch,
	}
}

func (r *OfficialRepository) target() (DistInfo, error) {
	if r.Platform != "linux" {
		return DistInfo{}, errors.New("官方版本安装仅支持 Linux fnOS，本机预览无法下载")
	}
	osRel := r.OSRelease
	if osRel == nil {
		osRel = func() (string, error) {
			data, err := os.ReadFile("/etc/os-release")
			return string(data), err
		}
	}
	text, err := osRel()
	if err != nil {
		return DistInfo{}, err
	}
	return Distribution(text, r.Platform, r.Arch)
}

func (r *OfficialRepository) request(ctx context.Context, rawURL string, timeout time.Duration) (*http.Response, context.CancelFunc, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	client := r.Client
	if client == nil {
		client = &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()
		cancel()
		return nil, nil, errors.New("官方仓库响应地址不符")
	}
	if resp.Request != nil && resp.Request.URL.String() != rawURL {
		resp.Body.Close()
		cancel()
		return nil, nil, errors.New("官方仓库响应地址不符")
	}
	return resp, cancel, nil
}

// Latest fetches the latest official nginx package metadata for channel.
func (r *OfficialRepository) Latest(ctx context.Context, channel string) (OfficialEntry, error) {
	if _, err := ChannelName(channel); err != nil {
		return OfficialEntry{}, err
	}
	dist, err := r.target()
	if err != nil {
		return OfficialEntry{}, err
	}
	channelPath := ""
	if channel == "mainline" {
		channelPath = "mainline/"
	}
	base := fmt.Sprintf("https://nginx.org/packages/%s%s/", channelPath, dist.Family)
	indexURL := fmt.Sprintf("%sdists/%s/nginx/binary-%s/Packages.gz", base, dist.Codename, dist.Architecture)

	resp, cancel, err := r.request(ctx, indexURL, 20*time.Second)
	if err != nil {
		return OfficialEntry{}, err
	}
	defer cancel()
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return OfficialEntry{}, fmt.Errorf("官方仓库请求失败：HTTP %d", resp.StatusCode)
	}
	gzBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxIndexBytes+1))
	if err != nil {
		return OfficialEntry{}, err
	}
	if len(gzBytes) > maxIndexBytes {
		return OfficialEntry{}, errors.New("官方仓库返回文件过大")
	}
	gz, err := gzip.NewReader(bytes.NewReader(gzBytes))
	if err != nil {
		return OfficialEntry{}, err
	}
	defer gz.Close()

	plain, err := io.ReadAll(io.LimitReader(gz, maxIndexUnzip+1))
	if err != nil {
		return OfficialEntry{}, err
	}
	if len(plain) > maxIndexUnzip {
		return OfficialEntry{}, errors.New("官方仓库索引解压后过大")
	}
	entry, err := ParsePackages(string(plain), dist.Architecture)
	if err != nil {
		return OfficialEntry{}, err
	}
	entry.Channel = channel
	entry.Distribution = fmt.Sprintf("%s %s / %s", dist.Family, dist.Codename, dist.Architecture)
	entry.URL = base + entry.Filename
	return entry, nil
}

// Download streams an official .deb package to target while verifying size and SHA256.
func (r *OfficialRepository) Download(ctx context.Context, entry OfficialEntry, target string) error {
	dist, err := r.target()
	if err != nil {
		return err
	}
	channelPath := ""
	if entry.Channel == "mainline" {
		channelPath = "mainline/"
	}
	prefix := fmt.Sprintf("https://nginx.org/packages/%s%s/pool/nginx/n/nginx/", channelPath, dist.Family)
	if !strings.HasPrefix(entry.URL, prefix) || !sha256LowerRe.MatchString(entry.SHA256) || entry.Size <= 0 || entry.Size > maxPackageBytes {
		return errors.New("官方软件包元数据无效")
	}

	resp, cancel, err := r.request(ctx, entry.URL, 120*time.Second)
	if err != nil {
		return err
	}
	defer cancel()
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("软件下载失败：HTTP %d", resp.StatusCode)
	}

	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	cleanup := func(cause error) error {
		_ = f.Close()
		_ = os.Remove(target)
		return cause
	}

	hasher := sha256.New()
	var written int64
	buf := make([]byte, 32*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			written += int64(n)
			if written > maxPackageBytes || written > entry.Size {
				return cleanup(errors.New("官方软件包大小不符"))
			}
			hasher.Write(buf[:n])
			if _, writeErr := f.Write(buf[:n]); writeErr != nil {
				return cleanup(errors.New("官方软件包写入失败"))
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return cleanup(readErr)
		}
	}
	if written != entry.Size || hex.EncodeToString(hasher.Sum(nil)) != entry.SHA256 {
		return cleanup(errors.New("官方软件包 SHA256 校验失败"))
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(target)
		return err
	}
	return nil
}
