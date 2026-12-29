package clash

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/hpyer/fnos-apps/packages/go/privilege"
)

const (
	defaultPrivilegedHelperDir = "/usr/local/lib/clash-for-fnos"
	healthCheckTimeout         = 15 * time.Second
	maxRestartAttempts         = 5
	availableCacheTTL          = 12 * time.Hour
	defaultUserAgentSuffix     = "clash.meta; clash"
	defaultGitHubMirror        = "https://ghproxy.io/"
	userAgentSuffixMax         = 200
	configTestTimeout          = 90 * time.Second
)

var (
	coreLogLevels = map[string]bool{
		"debug": true, "info": true, "warning": true, "error": true, "silent": true,
	}
	legacyMirrorHosts = map[string]bool{"ghfast.top": true}
	asciiPrintableRe  = regexp.MustCompile(`^[\x20-\x7e]*$`)
	versionFileRe     = regexp.MustCompile(`(?m)^version\s*=\s*(\d+\.\d+\.\d+)\s*$`)
	secretHex48Re     = regexp.MustCompile(`^[a-f0-9]{48}$`)
	vmRSSRe           = regexp.MustCompile(`(?m)^VmRSS:\s+(\d+)\s+kB`)
	procUIDRe         = regexp.MustCompile(`(?m)^Uid:\s+(\d+)`)
	procCapEffRe      = regexp.MustCompile(`(?m)^CapEff:\s*([0-9a-fA-F]+)`)

	startSteps = []ProgressStep{
		{Key: "core", Label: "校验内核"},
		{Key: "data", Label: "准备外部数据"},
		{Key: "verify", Label: "校验配置"},
		{Key: "launch", Label: "启动内核"},
	}
	applySteps = []ProgressStep{
		{Key: "data", Label: "准备外部数据"},
		{Key: "verify", Label: "校验配置"},
		{Key: "save", Label: "保存配置"},
		{Key: "launch", Label: "应用配置"},
	}
	validateSteps = []ProgressStep{
		{Key: "data", Label: "准备外部数据"},
		{Key: "verify", Label: "校验配置"},
	}
)

// NormalizeUserAgentSuffix validates the user-configurable User-Agent suffix.
func NormalizeUserAgentSuffix(value string) (string, error) {
	text := strings.TrimSpace(value)
	if len(text) > userAgentSuffixMax {
		return "", fail(fmt.Sprintf("User-Agent 自定义部分不能超过 %d 个字符", userAgentSuffixMax), http.StatusBadRequest)
	}
	if !asciiPrintableRe.MatchString(text) {
		return "", fail("User-Agent 自定义部分只能包含 ASCII 可见字符", http.StatusBadRequest)
	}
	return text, nil
}

// ManagerState is persisted in state.json under TRIM_PKGVAR.
type ManagerState struct {
	AutoStart            bool              `json:"autoStart"`
	AutoRestart          bool              `json:"autoRestart"`
	LogLevel             string            `json:"logLevel"`
	LogRetentionDays     int               `json:"logRetentionDays"`
	Channel              string            `json:"channel"`
	ControllerSecret     string            `json:"controllerSecret"`
	Mode                 string            `json:"mode"`
	TunEnabled           bool              `json:"tunEnabled"`
	MixedPort            int               `json:"mixedPort"`
	HTTPPort             int               `json:"httpPort"`
	SocksPort            int               `json:"socksPort"`
	AllowLan             bool              `json:"allowLan"`
	NetworkManaged       bool              `json:"networkManaged"`
	AutoSystemProxy      bool              `json:"autoSystemProxy"`
	GitHubMirror         string            `json:"githubMirror"`
	DelayIntervalMinutes int               `json:"delayIntervalMinutes"`
	DelayTestURL         string            `json:"delayTestUrl"`
	DelayConcurrency     int               `json:"delayConcurrency"`
	UnifiedDelay         bool              `json:"unifiedDelay"`
	TCPConcurrent        bool              `json:"tcpConcurrent"`
	UserAgentSuffix      string            `json:"userAgentSuffix"`
	DataAutoUpdate       bool              `json:"dataAutoUpdate"`
	DataIntervalHours    int               `json:"dataIntervalHours"`
	DataModel            string            `json:"dataModel"`
	DataURLs             map[string]string `json:"dataUrls"`
	DataUpdatedAt        map[string]string `json:"dataUpdatedAt"`
}

// TrafficSample is broadcast over SSE /api/traffic/stream.
type TrafficSample struct {
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
	At   int64 `json:"at"`
}

// JobState tracks an asynchronous core install/activate/rollback/remove operation.
type JobState struct {
	State    string `json:"state"`
	Action   string `json:"action"`
	ID       string `json:"id"`
	Message  string `json:"message"`
	Received int64  `json:"received"`
	Total    int64  `json:"total"`
}

// AvailableCatalog is persisted in available.json.
type AvailableCatalog struct {
	Channel   string             `json:"channel"`
	Entries   []CoreCatalogEntry `json:"entries"`
	CheckedAt string             `json:"checkedAt"`
	Error     string             `json:"error"`
	Fallback  bool               `json:"fallback"`
}

// CoreEntry represents an embedded or installed mihomo binary on disk.
type CoreEntry struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	Version      string `json:"version"`
	Channel      string `json:"channel"`
	ChannelLabel string `json:"channelLabel"`
	Tag          string `json:"tag,omitempty"`
	Build        string `json:"build,omitempty"`
	Arch         string `json:"arch"`
	Path         string `json:"path,omitempty"`
	BinarySHA256 string `json:"binarySha256,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
	Size         int64  `json:"size,omitempty"`
	Source       string `json:"source,omitempty"`
	Repository   string `json:"repository,omitempty"`
	License      string `json:"license,omitempty"`
	PublishedAt  string `json:"publishedAt,omitempty"`
	Verified     bool   `json:"verified,omitempty"`
	Fallback     bool   `json:"fallback,omitempty"`
	InstalledAt  string `json:"installedAt,omitempty"`
	Label        string `json:"label,omitempty"`
}

// AuthInput carries decrypted admin credentials for privilege escalation.
type AuthInput struct {
	Password string
	User     string
}

// CommandOptions configures Manager.Run invocations.
type CommandOptions struct {
	Timeout time.Duration
	Cwd     string
	Env     map[string]string
}

// CommandRunner executes an external command without a shell.
type CommandRunner func(ctx context.Context, binary string, args []string, opts CommandOptions) (string, error)

// ManagerOptions configures NewManager.
type ManagerOptions struct {
	AppRoot               string
	Platform              string
	Arch                  string
	Fetcher               RequestFunc
	Run                   CommandRunner
	Now                   func() int64
	Resolver              HostResolver
	SystemEnvironmentFile string
	PrivilegedHelperDir   string
	BootstrapData         *bool
}

// Manager is the central coordinator for Clash for fnOS.
type Manager struct {
	Root                  string
	AppRoot               string
	Platform              string
	Arch                  string
	Fetcher               RequestFunc
	Run                   CommandRunner
	Now                   func() int64
	Resolver              HostResolver
	SystemEnvironmentFile string
	PrivilegedHelperDir   string
	BootstrapData         bool

	Privilege   *privilege.Broker
	Preparation *PreparationProgress
	Repository  *CoreRepository
	Config      *ConfigService
	Logs        *LogHub
	TrafficStat *TrafficStats

	RuntimeDir        string
	SocketPath        string
	RuntimeConfigPath string
	CoresDir          string
	InstalledDir      string
	EmbeddedDir       string
	StateFile         string
	CustomRulesFile   string
	ActiveFile        string
	AvailableFile     string
	StatsFile         string
	LogFile           string

	State           ManagerState
	CustomRules     CustomRuleStore
	Version         string
	UserAgentPrefix string
	ActiveID        string
	PreviousID      string
	EmbeddedEntry   *CoreEntry
	PackageMeta     map[string]any

	CoreState       string
	LastError       string
	CoreVersion     string
	CoreFlavorName  string
	RuntimeMode     string
	StartedAt       int64
	CapabilityError string

	Traffic         TrafficSample
	SessionTotals   ByteTotals
	Memory          int64
	ConnectionCount int
	Available       AvailableCatalog
	Job             JobState

	opMu     sync.Mutex
	mu       sync.Mutex
	core     *CoreProcess
	closed   bool
	stopping bool

	restartAttempts int
	restartTimer    *time.Timer
	streamCancel    context.CancelFunc
	schedulerStop   chan struct{}
	trafficStop     chan struct{}
	autoStartDone   chan struct{}

	jobCancel context.CancelFunc
	jobDone   chan struct{}
	checking  bool

	connSamples     map[string]ByteTotals
	topology        *TrafficTopology
	topologyAt      int64
	statsDirty      bool
	statsBusy       bool
	lastStatsFlush  int64
	summaryAt       int64
	lastDelayAt     int64
	lastLogPruneAt  int64
	schedulerBusy   bool

	trafficSubsMu sync.Mutex
	trafficSubs   map[chan TrafficSample]struct{}
}

func resolveBinary(binary string) string {
	if strings.ContainsRune(binary, os.PathSeparator) {
		return binary
	}
	if found, err := exec.LookPath(binary); err == nil {
		return found
	}
	for _, dir := range []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		candidate := filepath.Join(dir, binary)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate
		}
	}
	return binary
}

func defaultCommandRunner(ctx context.Context, binary string, args []string, opts CommandOptions) (string, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, resolveBinary(binary), args...)
	if opts.Cwd != "" {
		cmd.Dir = opts.Cwd
	}
	if len(opts.Env) > 0 {
		env := os.Environ()
		for k, v := range opts.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	out := buf.String()
	if len(out) > 32768 {
		out = out[len(out)-32768:]
	}
	out = strings.TrimSpace(out)
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		lines := strings.Split(out, "\n")
		if len(lines) > 3 {
			lines = lines[len(lines)-3:]
		}
		tailMsg := strings.TrimSpace(strings.Join(lines, " "))
		if len(tailMsg) > 300 {
			tailMsg = tailMsg[:300]
		}
		if tailMsg != "" {
			return "", fmt.Errorf("命令执行超时（%s）", tailMsg)
		}
		return "", errors.New("命令执行超时")
	}
	if err != nil {
		if out != "" {
			return "", errors.New(out)
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("命令退出状态 %d", exitErr.ExitCode())
		}
		return "", err
	}
	return out, nil
}

func defaultHTTPFetcher(ctx context.Context, rawURL string, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return client.Do(req)
}

func archName(goarch string) string {
	switch goarch {
	case "amd64", "x64", "x86_64":
		return "x86_64"
	case "arm64":
		return "arm64"
	default:
		return ""
	}
}

func coreTypeLabel(channel string) string {
	switch channel {
	case "smart":
		return "Smart版"
	case "metacubex-test":
		return "测试版"
	default:
		return "稳定版"
	}
}

func defaultManagerState() ManagerState {
	return ManagerState{
		AutoStart:            true,
		AutoRestart:          true,
		LogLevel:             "info",
		LogRetentionDays:     30,
		Channel:              "metacubex-stable",
		Mode:                 "rule",
		TunEnabled:           false,
		MixedPort:            7890,
		HTTPPort:             0,
		SocksPort:            0,
		AllowLan:             false,
		NetworkManaged:       true,
		AutoSystemProxy:      false,
		GitHubMirror:         defaultGitHubMirror,
		DelayIntervalMinutes: 30,
		DelayTestURL:         defaultTestURL,
		DelayConcurrency:     5,
		UnifiedDelay:         true,
		TCPConcurrent:        true,
		UserAgentSuffix:      defaultUserAgentSuffix,
		DataAutoUpdate:       false,
		DataIntervalHours:    24,
		DataModel:            "standard",
		DataURLs:             DatasetDefaults(),
		DataUpdatedAt:        map[string]string{},
	}
}

// NewManager constructs an uninitialized Clash Manager.
func NewManager(root string, opts ManagerOptions) *Manager {
	platform := opts.Platform
	if platform == "" {
		platform = runtime.GOOS
	}
	arch := opts.Arch
	if arch == "" {
		arch = runtime.GOARCH
	}
	fetcher := opts.Fetcher
	if fetcher == nil {
		fetcher = defaultHTTPFetcher
	}
	runner := opts.Run
	if runner == nil {
		runner = defaultCommandRunner
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() int64 { return time.Now().UnixMilli() }
	}
	sysEnvFile := opts.SystemEnvironmentFile
	if sysEnvFile == "" {
		sysEnvFile = "/etc/environment"
	}
	helperDir := opts.PrivilegedHelperDir
	if helperDir == "" {
		helperDir = defaultPrivilegedHelperDir
	}
	bootstrapData := true
	if opts.BootstrapData != nil {
		bootstrapData = *opts.BootstrapData
	}

	m := &Manager{
		Root:                  root,
		AppRoot:               opts.AppRoot,
		Platform:              platform,
		Arch:                  arch,
		Fetcher:               fetcher,
		Run:                   runner,
		Now:                   nowFn,
		Resolver:              opts.Resolver,
		SystemEnvironmentFile: sysEnvFile,
		PrivilegedHelperDir:   helperDir,
		BootstrapData:         bootstrapData,
		Preparation:           NewPreparationProgress(nowFn),
		TrafficStat:           NewTrafficStats(nowFn),
		RuntimeDir:            filepath.Join(root, "runtime"),
		SocketPath:            filepath.Join(root, "runtime", "controller.sock"),
		RuntimeConfigPath:     filepath.Join(root, "runtime", "config.yaml"),
		CoresDir:              filepath.Join(root, "cores"),
		InstalledDir:          filepath.Join(root, "cores", "installed"),
		EmbeddedDir:           filepath.Join(root, "cores", "embedded"),
		StateFile:             filepath.Join(root, "state.json"),
		CustomRulesFile:       filepath.Join(root, "custom-rules.json"),
		ActiveFile:            filepath.Join(root, "cores", "active.json"),
		AvailableFile:         filepath.Join(root, "available.json"),
		StatsFile:             filepath.Join(root, "stats.json"),
		LogFile:               filepath.Join(root, "logs", "manager.log"),
		State:                 defaultManagerState(),
		CustomRules:           DefaultCustomRuleStore(),
		CoreState:             "stopped",
		Available:             AvailableCatalog{Channel: "metacubex-stable", Entries: []CoreCatalogEntry{}},
		Job:                   JobState{State: "idle", Message: "尚无操作"},
		Version:               "0.1.0",
		connSamples:           make(map[string]ByteTotals),
		trafficSubs:           make(map[chan TrafficSample]struct{}),
	}

	m.Privilege = privilege.NewBroker(helperDir, func(ctx context.Context, bin string, args []string, timeout time.Duration) (string, error) {
		return m.Run(ctx, bin, args, CommandOptions{Timeout: timeout})
	})
	m.Privilege.Redact = func(s string) string {
		return Redact(s, []string{m.State.ControllerSecret})
	}
	fetchWithUA := func(ctx context.Context, u string, h map[string]string) (*http.Response, error) {
		return m.Fetcher(ctx, u, m.withUserAgent(h))
	}
	m.Repository = NewCoreRepository(
		fetchWithUA,
		nowFn,
		func(u string) string { return MirrorGithubURL(u, m.State.GitHubMirror) },
		func(u string) string { return UnmirrorGithubURL(u, m.State.GitHubMirror) },
	)
	return m
}

// Init prepares directories, loads state/config/stats, unpacks embedded core, and launches auto-start if enabled.
func (m *Manager) Init() error {
	for _, dir := range []string{
		m.Root, m.RuntimeDir, m.CoresDir, m.InstalledDir, m.EmbeddedDir,
		filepath.Join(m.Root, "logs"), filepath.Join(m.RuntimeDir, "staging"),
	} {
		if err := EnsureDir(dir, 0o700); err != nil {
			return err
		}
	}
	m.Logs = NewLogHub(LogHubOptions{
		File:       m.LogFile,
		ExtraFiles: []string{filepath.Join(m.Root, "logs", "stdout.log")},
		Now:        m.Now,
		Secrets:    func() []string { return []string{m.State.ControllerSecret} },
	})
	if err := m.Logs.Init(); err != nil {
		return err
	}

	m.Version = m.readAppVersion()
	var storedRaw map[string]json.RawMessage
	hasStored, err := ReadJSON(m.StateFile, &storedRaw)
	if err != nil {
		return err
	}
	if hasStored {
		if raw, err := os.ReadFile(m.StateFile); err == nil {
			_ = json.Unmarshal(raw, &m.State)
		}
	}
	m.State.DataURLs = NormalizeDatasetURLs(m.State.DataURLs)
	if m.State.DataUpdatedAt == nil {
		m.State.DataUpdatedAt = map[string]string{}
	}
	if _, ok := ModelURLs[m.State.DataModel]; !ok {
		m.State.DataModel = "standard"
	}

	stateChanged := false
	normMirror := NormalizeMirror(m.State.GitHubMirror)
	if normMirror == "" {
		m.State.GitHubMirror = defaultGitHubMirror
	} else if u, err := url.Parse(normMirror); err == nil && legacyMirrorHosts[u.Hostname()] {
		m.State.GitHubMirror = defaultGitHubMirror
		stateChanged = true
	}
	if m.State.DelayIntervalMinutes < 0 || m.State.DelayIntervalMinutes > 1440 {
		m.State.DelayIntervalMinutes = 30
	}
	if m.State.DelayConcurrency < 1 || m.State.DelayConcurrency > 20 {
		m.State.DelayConcurrency = 5
	}
	if m.State.LogRetentionDays < 1 || m.State.LogRetentionDays > 365 {
		m.State.LogRetentionDays = 30
	}
	m.Logs.SetRetentionDays(m.State.LogRetentionDays)
	_, _ = m.Logs.PruneOlderThan(m.State.LogRetentionDays)
	if !secretHex48Re.MatchString(m.State.ControllerSecret) {
		m.State.ControllerSecret = RandomSecret(24)
		stateChanged = true
	}
	if entries, err := os.ReadDir(filepath.Join(m.RuntimeDir, "staging")); err == nil {
		for _, e := range entries {
			_ = os.RemoveAll(filepath.Join(m.RuntimeDir, "staging", e.Name()))
		}
	}
	if _, ok := Channels[m.State.Channel]; !ok {
		m.State.Channel = "metacubex-stable"
	}
	if !coreLogLevels[m.State.LogLevel] {
		m.State.LogLevel = "info"
	}
	if ua, err := NormalizeUserAgentSuffix(m.State.UserAgentSuffix); err == nil {
		m.State.UserAgentSuffix = ua
	} else {
		m.State.UserAgentSuffix = defaultUserAgentSuffix
	}

	m.Config = NewConfigService(m.Root, m.SocketPath, m.State.ControllerSecret, m.State.LogLevel, func(ctx context.Context, u string, h map[string]string) (*http.Response, error) {
		return m.GitHubFetch(ctx, u, h)
	}, m.Resolver)
	if err := m.Config.Init(); err != nil {
		return err
	}
	m.loadCustomRules()

	var seedInfo *ConfigInfo
	if m.Config.MigratedInfo != nil {
		seedInfo = m.Config.MigratedInfo
	} else if active, err := m.Config.ReadActive(); err == nil {
		seedInfo = &active.Info
	}

	hasNetworkManaged := hasStored && string(storedRaw["networkManaged"]) == "true"
	if !hasNetworkManaged && (m.Config.MigratedInfo != nil || (hasStored && string(storedRaw["networkManaged"]) == "false")) {
		if seedInfo != nil && seedInfo.Ports["mixed"] > 0 {
			m.State.MixedPort = seedInfo.Ports["mixed"]
		} else {
			m.State.MixedPort = 7890
		}
		if seedInfo != nil && seedInfo.Ports["http"] > 0 && seedInfo.Ports["http"] != m.State.MixedPort {
			m.State.HTTPPort = seedInfo.Ports["http"]
		} else {
			m.State.HTTPPort = 0
		}
		if seedInfo != nil && seedInfo.Ports["socks"] > 0 && seedInfo.Ports["socks"] != m.State.MixedPort && seedInfo.Ports["socks"] != m.State.HTTPPort {
			m.State.SocksPort = seedInfo.Ports["socks"]
		} else {
			m.State.SocksPort = 0
		}
		m.State.AllowLan = seedInfo != nil && seedInfo.AllowLan != nil && *seedInfo.AllowLan
		m.State.NetworkManaged = true
		stateChanged = true
	} else if !m.State.NetworkManaged {
		if m.State.MixedPort <= 0 {
			m.State.MixedPort = 7890
		}
		m.State.NetworkManaged = true
		stateChanged = true
	}
	if !hasStored || storedRaw["tunEnabled"] == nil {
		m.State.TunEnabled = seedInfo != nil && seedInfo.TunEnabled
		stateChanged = true
	}
	if m.State.Mode != "rule" && m.State.Mode != "global" && m.State.Mode != "direct" {
		if seedInfo != nil && (seedInfo.Mode == "rule" || seedInfo.Mode == "global" || seedInfo.Mode == "direct") {
			m.State.Mode = seedInfo.Mode
		} else {
			m.State.Mode = "rule"
		}
		stateChanged = true
	}
	if m.State.HTTPPort == m.State.MixedPort {
		m.State.HTTPPort = 0
	}
	if m.State.SocksPort == m.State.MixedPort || m.State.SocksPort == m.State.HTTPPort {
		m.State.SocksPort = 0
	}
	if proxyState := m.systemProxyState(); proxyState.Enabled && !m.State.AutoSystemProxy {
		m.State.AutoSystemProxy = true
		stateChanged = true
	}
	if stateChanged {
		if err := m.saveState(); err != nil {
			return err
		}
	}

	m.loadActive()
	m.loadAvailable()
	m.EmbeddedEntry = m.ensureEmbedded()
	if m.ActiveID == "" || m.findEntry(m.ActiveID) == nil {
		if m.EmbeddedEntry != nil {
			m.ActiveID = m.EmbeddedEntry.ID
			m.PreviousID = ""
			_ = m.writeActive()
			m.Log("info", fmt.Sprintf("已选择内置 Core %s（%s）", m.EmbeddedEntry.Version, m.EmbeddedEntry.Arch), "app")
		} else {
			m.ActiveID = ""
			m.Log("error", "未找到内置 Core，请检查应用包是否完整", "app")
		}
	}
	if entries, err := os.ReadDir(m.InstalledDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() || e.Type()&os.ModeSymlink != 0 || e.Name() == m.ActiveID {
				continue
			}
			if m.findEntry(e.Name()) != nil {
				continue
			}
			_ = os.RemoveAll(filepath.Join(m.InstalledDir, e.Name()))
			m.Log("warning", "已清理不完整的 Core 版本目录 "+e.Name(), "app")
		}
	}

	m.loadTrafficStats()
	m.Log("info", "Clash 管理服务已启动，Core 渠道 "+m.State.Channel, "app")
	m.startScheduler()
	m.startTrafficSampling()
	m.refreshUserAgentPrefix()

	if m.State.AutoStart && m.ActiveID != "" {
		m.CoreState = "starting"
		done := make(chan struct{})
		m.autoStartDone = done
		go func() {
			defer close(done)
			m.opMu.Lock()
			defer m.opMu.Unlock()
			err := m.withPreparation("启动内核", startSteps, func() error {
				_, startErr := m.startInternal(AuthInput{}, true)
				return startErr
			})
			if err != nil {
				m.mu.Lock()
				m.CoreState = "error"
				m.LastError = err.Error()
				m.mu.Unlock()
				m.Log("error", "自动启动 Core 失败："+err.Error(), "app")
			}
		}()
	}
	return nil
}

func (m *Manager) readAppVersion() string {
	for _, p := range []string{filepath.Join(m.AppRoot, "version"), filepath.Join(m.AppRoot, "..", "version")} {
		if raw, err := os.ReadFile(p); err == nil {
			if match := versionFileRe.FindSubmatch(raw); match != nil {
				return string(match[1])
			}
		}
	}
	return "0.1.0"
}

func (m *Manager) saveState() error {
	return AtomicJSON(m.StateFile, m.State, 0o600)
}

func (m *Manager) loadActive() {
	var data struct {
		ID         string `json:"id"`
		PreviousID string `json:"previousId"`
	}
	if ok, _ := ReadJSON(m.ActiveFile, &data); ok {
		m.ActiveID = data.ID
		m.PreviousID = data.PreviousID
	}
}

func (m *Manager) writeActive() error {
	return AtomicJSON(m.ActiveFile, map[string]any{
		"id":          m.ActiveID,
		"previousId":  m.PreviousID,
		"activatedAt": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
	}, 0o600)
}

func (m *Manager) loadAvailable() {
	var stored AvailableCatalog
	ok, err := ReadJSON(m.AvailableFile, &stored)
	if err != nil || !ok || stored.CheckedAt == "" {
		return
	}
	checked, err := time.Parse(time.RFC3339, stored.CheckedAt)
	if err != nil || time.Since(checked) > availableCacheTTL {
		return
	}
	if _, ok := Channels[stored.Channel]; !ok {
		return
	}
	if stored.Entries == nil {
		stored.Entries = []CoreCatalogEntry{}
	}
	stored.Error = ""
	m.Available = stored
}

// Log records a redacted log line.
func (m *Manager) Log(level, message, source string) {
	if m.Logs != nil {
		m.Logs.Add(level, message, source)
	}
}

func (m *Manager) withPreparation(label string, steps []ProgressStep, fn func() error) error {
	if m.Preparation.Active() {
		return fn()
	}
	m.Preparation.Start(label, steps)
	err := fn()
	if err != nil {
		m.Preparation.Fail(err.Error())
		return err
	}
	m.Preparation.Done()
	return nil
}

// PreparationSnapshot returns the current multi-step preparation progress.
func (m *Manager) PreparationSnapshot() PreparationSnapshot {
	return m.Preparation.Snapshot()
}

// UserAgentPrefixText returns the generated Mihomo/ClashForFNOS prefix.
func (m *Manager) UserAgentPrefixText() string {
	if m.UserAgentPrefix != "" {
		return m.UserAgentPrefix
	}
	return fmt.Sprintf("Mihomo/unknown; ClashForFNOS/v%s", m.Version)
}

// UserAgent returns the full outgoing User-Agent header value.
func (m *Manager) UserAgent() string {
	prefix := m.UserAgentPrefixText()
	if m.State.UserAgentSuffix != "" {
		return prefix + "; " + m.State.UserAgentSuffix
	}
	return prefix
}

func (m *Manager) refreshUserAgentPrefix() string {
	ver := ""
	if m.ActiveID != "" {
		if e := m.findEntry(m.ActiveID); e != nil {
			ver = e.Version
		}
	}
	if ver == "" {
		ver = m.CoreVersion
	}
	ver = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(ver, "v"), "V"))
	if ver != "" {
		m.UserAgentPrefix = fmt.Sprintf("Mihomo/v%s; ClashForFNOS/v%s", ver, m.Version)
	} else {
		m.UserAgentPrefix = fmt.Sprintf("Mihomo/unknown; ClashForFNOS/v%s", m.Version)
	}
	return m.UserAgentPrefix
}

func (m *Manager) withUserAgent(headers map[string]string) map[string]string {
	out := make(map[string]string, len(headers)+1)
	for k, v := range headers {
		if !strings.EqualFold(k, "user-agent") {
			out[k] = v
		}
	}
	out["user-agent"] = m.UserAgent()
	return out
}

// PlatformSupported reports whether this host can execute Linux x86_64/arm64 mihomo binaries.
func (m *Manager) PlatformSupported() bool {
	return m.Platform == "linux" && archName(m.Arch) != ""
}

func (m *Manager) controller() *ControllerClient {
	return NewControllerClient(m.SocketPath)
}

func (m *Manager) requireController() (*ControllerClient, error) {
	m.mu.Lock()
	running := m.CoreState == "running" && m.core != nil
	m.mu.Unlock()
	if !running {
		return nil, fail("Core 未运行，请先启动 Core", http.StatusConflict)
	}
	return m.controller(), nil
}

// SubscribeTraffic registers a subscriber channel for live /api/traffic/stream updates.
func (m *Manager) SubscribeTraffic() (<-chan TrafficSample, func()) {
	ch := make(chan TrafficSample, 16)
	m.trafficSubsMu.Lock()
	m.trafficSubs[ch] = struct{}{}
	m.trafficSubsMu.Unlock()
	return ch, func() {
		m.trafficSubsMu.Lock()
		if _, ok := m.trafficSubs[ch]; ok {
			delete(m.trafficSubs, ch)
			close(ch)
		}
		m.trafficSubsMu.Unlock()
	}
}

func (m *Manager) publishTraffic(sample TrafficSample) {
	m.mu.Lock()
	m.Traffic = sample
	m.mu.Unlock()
	m.trafficSubsMu.Lock()
	for ch := range m.trafficSubs {
		select {
		case ch <- sample:
		default:
		}
	}
	m.trafficSubsMu.Unlock()
}

// MirrorURL applies the configured GitHub mirror prefix to url.
func (m *Manager) MirrorURL(rawURL string) string {
	return MirrorGithubURL(rawURL, m.State.GitHubMirror)
}

// GitHubFetch performs an HTTP GET with mirror fallback to direct GitHub on 403/404/429/5xx/network error.
func (m *Manager) GitHubFetch(ctx context.Context, rawURL string, headers map[string]string) (*http.Response, error) {
	target := MirrorGithubURL(rawURL, m.State.GitHubMirror)
	reqHeaders := m.withUserAgent(headers)
	if target == rawURL {
		return m.Fetcher(ctx, rawURL, reqHeaders)
	}
	resp, err := m.Fetcher(ctx, target, reqHeaders)
	if err == nil && resp.StatusCode != 403 && resp.StatusCode != 404 && resp.StatusCode != 429 && resp.StatusCode < 500 {
		return resp, nil
	}
	if err == nil {
		status := resp.StatusCode
		resp.Body.Close()
		m.Log("warning", fmt.Sprintf("GitHub 加速地址返回 HTTP %d，改用直连", status), "app")
	} else {
		m.Log("warning", fmt.Sprintf("GitHub 加速地址请求失败：%s，改用直连", err.Error()), "app")
	}
	return m.Fetcher(ctx, rawURL, reqHeaders)
}

// NetworkSettingsView returns app-managed proxy port and LAN settings.
func (m *Manager) NetworkSettingsView() NetworkSettings {
	mixed := m.State.MixedPort
	if mixed <= 0 {
		mixed = 7890
	}
	return NetworkSettings{
		Ports:    NetworkPorts{Mixed: mixed, HTTP: m.State.HTTPPort, Socks: m.State.SocksPort},
		AllowLan: m.State.AllowLan,
	}
}

// HealthSettingsView returns app-managed latency settings.
func (m *Manager) HealthSettingsView() HealthSettings {
	return HealthSettings{
		UnifiedDelay:  m.State.UnifiedDelay,
		TCPConcurrent: m.State.TCPConcurrent,
	}
}

func (m *Manager) effectiveInfo(info ConfigInfo) ConfigInfo {
	ports := make(map[string]int, len(info.Ports)+3)
	for k, v := range info.Ports {
		ports[k] = v
	}
	if m.State.MixedPort > 0 {
		ports["mixed"] = m.State.MixedPort
	} else if ports["mixed"] == 0 {
		ports["mixed"] = 7890
	}
	if m.State.HTTPPort > 0 {
		ports["http"] = m.State.HTTPPort
	} else {
		delete(ports, "http")
	}
	if m.State.SocksPort > 0 {
		ports["socks"] = m.State.SocksPort
	} else {
		delete(ports, "socks")
	}
	allowLan := m.State.AllowLan
	mode := m.State.Mode
	if mode == "" {
		mode = "rule"
	}
	tunDev := info.TunDevice
	if tunDev == "" {
		tunDev = "Meta"
	}
	return ConfigInfo{
		Ports:      ports,
		AllowLan:   &allowLan,
		Mode:       mode,
		LogLevel:   m.State.LogLevel,
		Keys:       info.Keys,
		ProxyCount: info.ProxyCount,
		TunEnabled: m.State.TunEnabled,
		TunDevice:  tunDev,
	}
}

func (m *Manager) runtimeOptions(forPreview bool) RuntimeComposeOptions {
	secret := m.State.ControllerSecret
	if forPreview {
		secret = "***"
	}
	netSettings := m.NetworkSettingsView()
	healthSettings := m.HealthSettingsView()
	mode := m.State.Mode
	if mode == "" {
		mode = "rule"
	}
	var tunOpts *TunOverlayOptions
	if m.State.TunEnabled {
		uid := os.Getuid()
		tunOpts = &TunOverlayOptions{
			Enabled:       true,
			InterfaceName: m.detectUplinkInterface(),
			ExcludeUID:    &uid,
			DNSServers:    m.systemDNSServers(),
		}
	} else {
		tunOpts = &TunOverlayOptions{Enabled: false}
	}
	rulesSnap := m.customRulesSnapshot()
	return RuntimeComposeOptions{
		SocketPath:  m.SocketPath,
		Secret:      secret,
		LogLevel:    m.State.LogLevel,
		Network:     &netSettings,
		Health:      &healthSettings,
		Mode:        mode,
		Tun:         tunOpts,
		CustomRules: rulesSnap.Rules,
	}
}

func (m *Manager) assertPortsFree(info ConfigInfo) error {
	if !m.PlatformSupported() {
		return nil
	}
	host := "127.0.0.1"
	if info.AllowLan != nil && *info.AllowLan {
		host = "0.0.0.0"
	}
	for name, port := range info.Ports {
		if port <= 0 {
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("%s:%d", host, port))
		if err != nil {
			return fail(fmt.Sprintf("代理端口 %d（%s）已被其他程序占用", port, name), http.StatusConflict)
		}
		_ = ln.Close()
	}
	return nil
}

// Close stops timers, streams, core process, restores system proxy, flushes stats, and closes logs.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.stopping = true
	if m.restartTimer != nil {
		m.restartTimer.Stop()
		m.restartTimer = nil
	}
	jobCancel := m.jobCancel
	jobDone := m.jobDone
	m.mu.Unlock()

	if m.schedulerStop != nil {
		close(m.schedulerStop)
		m.schedulerStop = nil
	}
	if m.trafficStop != nil {
		close(m.trafficStop)
		m.trafficStop = nil
	}
	if jobCancel != nil {
		jobCancel()
	}
	m.stopStreams()
	if m.CoreState == "running" {
		m.sampleTraffic(true)
	}
	m.mu.Lock()
	proc := m.core
	m.core = nil
	m.CoreState = "stopped"
	m.mu.Unlock()
	if proc != nil {
		proc.Stop(8 * time.Second)
	}
	m.mu.Lock()
	m.connSamples = make(map[string]ByteTotals)
	m.mu.Unlock()
	m.TrafficStat.ResetSession()
	m.flushTrafficStats()
	if _, err := m.applySystemProxy(false, AuthInput{}); err != nil {
		m.Log("warning", "停止应用时恢复系统代理失败："+err.Error(), "app")
	}
	if jobDone != nil {
		<-jobDone
	}
	if m.Logs != nil {
		m.Logs.Close()
	}
	return nil
}
