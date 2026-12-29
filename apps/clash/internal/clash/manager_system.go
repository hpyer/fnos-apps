package clash

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hpyer/fnos-apps/packages/go/privilege"
)

var (
	proxyEnvLineRe    = regexp.MustCompile(`(?i)^(?:http_proxy|https_proxy|all_proxy)\s*=`)
	proxyEnvPortRe    = regexp.MustCompile(`(?i)^(?:[^=]+)=\s*["']?(?:https?://)?(?:127\.0\.0\.1|localhost):(\d+)`)
	defaultRouteDevRe = regexp.MustCompile(`\bdefault\b[^\n]*\bdev\s+(\S+)`)
	virtualIfaceRe    = regexp.MustCompile(`^(?:utun|tun|docker|br-|veth|virbr|lo)`)
	tunIfaceRe        = regexp.MustCompile(`(?i)^tun\d+$`)
	metaOrTunRe       = regexp.MustCompile(`(?i)^(Meta|tun\d+)$`)
	nameserverLineRe  = regexp.MustCompile(`^\s*nameserver\s+(\S+)`)
)

type systemProxyInfo struct {
	Enabled bool
	Port    int
}

type coreCapInfo struct {
	Known       bool  `json:"known"`
	UID         *int  `json:"uid"`
	CapNetAdmin *bool `json:"capNetAdmin"`
	Root        bool  `json:"root"`
}

type tunStatusInfo struct {
	Configured       bool        `json:"configured"`
	Active           bool        `json:"active"`
	Device           string      `json:"device"`
	TunDevicePresent bool        `json:"tunDevicePresent"`
	Capability       coreCapInfo `json:"capability"`
	Message          string      `json:"message"`
}

func (m *Manager) systemProxyState() systemProxyInfo {
	raw, _ := os.ReadFile(m.SystemEnvironmentFile)
	ports := m.NetworkSettingsView().Ports
	port := ports.Mixed
	if port == 0 {
		port = ports.HTTP
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if !proxyEnvLineRe.MatchString(line) {
			continue
		}
		if match := proxyEnvPortRe.FindStringSubmatch(line); match != nil {
			if p, err := strconv.Atoi(match[1]); err == nil && p == port {
				return systemProxyInfo{Enabled: true, Port: port}
			}
		}
	}
	return systemProxyInfo{Enabled: false, Port: port}
}

func (m *Manager) systemProxyWritable() bool {
	f, err := os.OpenFile(m.SystemEnvironmentFile, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

func (m *Manager) serviceHelperReady() bool {
	ok1, _ := PathExists(filepath.Join(m.PrivilegedHelperDir, "system-proxy"))
	ok2, _ := PathExists(filepath.Join(m.PrivilegedHelperDir, "core-caps"))
	return ok1 && ok2
}

func (m *Manager) privilegedRun(helper string, args []string, auth AuthInput, allowPackageOwned bool) (string, error) {
	out, err := m.Privilege.PrivilegedRun(context.Background(), helper, args, privilege.RunOptions{
		Password:          auth.Password,
		User:              auth.User,
		AllowPackageOwned: allowPackageOwned,
	})
	if err != nil {
		var pErr *privilege.PrivilegeError
		if errors.As(err, &pErr) {
			return "", fail(pErr.Message, pErr.Status)
		}
		return "", err
	}
	return out, nil
}

// InitializeServiceMode installs root-owned helpers and sudoers rules.
func (m *Manager) InitializeServiceMode(auth AuthInput) (map[string]any, error) {
	if m.closed {
		return nil, fail("管理服务正在停止", http.StatusServiceUnavailable)
	}
	source := filepath.Join(m.AppRoot, "bin", "setup-privileges")
	if ok, _ := PathExists(source); !ok {
		return nil, fail("应用包缺少服务模式初始化脚本", http.StatusInternalServerError)
	}
	targetArg := m.AppRoot
	if !strings.HasSuffix(targetArg, "/target") {
		targetArg = filepath.Join(m.AppRoot, "target")
	}
	output, err := m.privilegedRun(source, []string{targetArg}, auth, true)
	if err != nil {
		var appErr *AppError
		if errors.As(err, &appErr) {
			return nil, err
		}
		return nil, fail("服务模式初始化失败："+Redact(err.Error(), []string{m.State.ControllerSecret, auth.Password}), http.StatusForbidden)
	}
	if !m.serviceHelperReady() {
		detail := strings.TrimSpace(Redact(output, []string{m.State.ControllerSecret, auth.Password}))
		if len(detail) > 300 {
			detail = detail[len(detail)-300:]
		}
		suffix := "，请检查管理员 sudo 权限"
		if detail != "" {
			suffix = fmt.Sprintf("（%s）", detail)
		}
		return nil, fail("服务模式初始化未生效：helper 未安装到 root 目录"+suffix, http.StatusForbidden)
	}
	m.Log("info", "服务模式已初始化（root 拥有 helper 与 sudoers 规则）", "app")
	return m.Status()
}

func (m *Manager) applyCoreCapabilities(corePath string, auth AuthInput) (bool, error) {
	helper := filepath.Join(m.PrivilegedHelperDir, "core-caps")
	if ok, _ := PathExists(helper); !ok && auth.Password != "" {
		if _, err := m.InitializeServiceMode(auth); err != nil {
			return false, err
		}
	}
	if ok, _ := PathExists(helper); !ok {
		m.CapabilityError = "服务模式未初始化：缺少 root 拥有的 core-caps helper"
		return false, nil
	}
	args := []string{"apply", m.Root}
	if corePath != "" {
		args = append(args, corePath)
	}
	if _, err := m.Run(context.Background(), helper, args, CommandOptions{Timeout: 15 * time.Second}); err == nil {
		m.CapabilityError = ""
		return true, nil
	}
	if _, err := m.privilegedRun(helper, args, auth, false); err != nil {
		m.CapabilityError = clampString(Redact(err.Error(), []string{m.State.ControllerSecret}), 300)
		m.Log("warning", "无法授予 Core 网络能力（TUN 可能不可用）："+m.CapabilityError, "app")
		var appErr *AppError
		if errors.As(err, &appErr) && auth.Password != "" {
			return false, err
		}
		return false, nil
	}
	m.CapabilityError = ""
	return true, nil
}

func (m *Manager) coreCapabilities() coreCapInfo {
	m.mu.Lock()
	pid := 0
	if m.core != nil {
		pid = m.core.PID()
	}
	m.mu.Unlock()
	if pid <= 0 {
		return coreCapInfo{}
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return coreCapInfo{}
	}
	uid := -1
	if match := procUIDRe.FindSubmatch(raw); match != nil {
		uid, _ = strconv.Atoi(string(match[1]))
	}
	capVal := uint64(0)
	if match := procCapEffRe.FindSubmatch(raw); match != nil {
		capVal, _ = strconv.ParseUint(string(match[1]), 16, 64)
	}
	hasNetAdmin := (capVal & 0x1000) != 0
	return coreCapInfo{
		Known:       true,
		UID:         &uid,
		CapNetAdmin: &hasNetAdmin,
		Root:        uid == 0,
	}
}

func (m *Manager) tunStatus() tunStatusInfo {
	tunDevFromCfg := ""
	if active, err := m.Config.ReadActive(); err == nil {
		tunDevFromCfg = active.Info.TunDevice
	}
	configured := m.State.TunEnabled
	var interfaces []string
	if entries, err := os.ReadDir("/sys/class/net"); err == nil {
		for _, e := range entries {
			interfaces = append(interfaces, e.Name())
		}
	}
	ifaceSet := make(map[string]bool, len(interfaces))
	for _, n := range interfaces {
		ifaceSet[n] = true
	}
	candidates := []string{}
	seen := map[string]bool{}
	addCand := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			candidates = append(candidates, name)
		}
	}
	addCand(tunDevFromCfg)
	addCand("Meta")
	for _, n := range interfaces {
		if tunIfaceRe.MatchString(n) {
			addCand(n)
		}
	}
	device := ""
	for _, name := range candidates {
		if !ifaceSet[name] {
			continue
		}
		if raw, err := os.ReadFile(fmt.Sprintf("/sys/class/net/%s/type", name)); err == nil {
			if strings.TrimSpace(string(raw)) == "65534" || metaOrTunRe.MatchString(name) {
				device = name
				break
			}
		} else if metaOrTunRe.MatchString(name) {
			device = name
			break
		}
	}
	_, tunDevErr := os.Stat("/dev/net/tun")
	tunPresent := tunDevErr == nil
	capInfo := m.coreCapabilities()
	active := configured && m.CoreState == "running" && device != ""
	msg := ""
	if configured {
		if m.CoreState != "running" {
			msg = "内核未运行，TUN 不会生效"
		} else if !tunPresent {
			msg = "系统缺少 /dev/net/tun，无法创建虚拟网卡"
		} else if capInfo.Known && capInfo.CapNetAdmin != nil && !*capInfo.CapNetAdmin {
			msg = "内核进程缺少 CAP_NET_ADMIN，无法创建 TUN 网卡（需要 root 或 setcap）"
			if m.CapabilityError != "" {
				msg += "：" + m.CapabilityError
			}
		} else if device == "" {
			msg = "未发现 TUN 网卡，请查看内核日志（可能需要 root/CAP_NET_ADMIN）"
		}
	}
	return tunStatusInfo{
		Configured:       configured,
		Active:           active,
		Device:           firstNonEmpty(device, tunDevFromCfg, "Meta"),
		TunDevicePresent: tunPresent,
		Capability:       capInfo,
		Message:          msg,
	}
}

func (m *Manager) applySystemProxy(enabled bool, auth AuthInput) (map[string]any, error) {
	ports := m.NetworkSettingsView().Ports
	port := ports.Mixed
	if port == 0 {
		port = ports.HTTP
	}
	if enabled && port == 0 {
		return nil, fail("配置中未设置 mixed-port 或 port，无法设置系统代理", http.StatusBadRequest)
	}
	helper := filepath.Join(m.PrivilegedHelperDir, "system-proxy")
	if ok, _ := PathExists(helper); !ok && auth.Password != "" {
		if _, err := m.InitializeServiceMode(auth); err != nil {
			return nil, err
		}
	}
	if ok, _ := PathExists(helper); !ok {
		return nil, fail("服务模式未初始化：缺少 root 拥有的系统代理 helper，请先初始化服务模式", http.StatusServiceUnavailable)
	}
	verb := "disable"
	if enabled {
		verb = "enable"
	}
	args := []string{verb, strconv.Itoa(port)}
	if _, err := m.Run(context.Background(), helper, args, CommandOptions{Timeout: 10 * time.Second}); err != nil {
		if _, pErr := m.privilegedRun(helper, args, auth, false); pErr != nil {
			var appErr *AppError
			if errors.As(pErr, &appErr) {
				return nil, pErr
			}
			return nil, fail("修改 NAS 系统代理失败（需要 root 权限）："+Redact(pErr.Error(), []string{m.State.ControllerSecret}), http.StatusForbidden)
		}
	}
	st := m.systemProxyState()
	if st.Enabled != enabled {
		return nil, fail("系统代理修改未生效，请检查 /etc/environment 权限", http.StatusBadRequest)
	}
	if enabled {
		m.Log("info", fmt.Sprintf("已开启 NAS 系统代理 127.0.0.1:%d", port), "app")
	} else {
		m.Log("info", "已关闭 NAS 系统代理", "app")
	}
	return m.Status()
}

// SetSystemProxy enables or disables the NAS system proxy via root helper.
func (m *Manager) SetSystemProxy(enabled bool, auth AuthInput) (map[string]any, error) {
	if m.closed {
		return nil, fail("管理服务正在停止", http.StatusServiceUnavailable)
	}
	if enabled && m.CoreState != "running" {
		m.State.AutoSystemProxy = true
		_ = m.saveState()
		m.Log("info", "已记录系统代理设置，启动 Core 后自动开启", "app")
		return m.Status()
	}
	if _, err := m.applySystemProxy(enabled, auth); err != nil {
		return nil, err
	}
	m.State.AutoSystemProxy = enabled
	if err := m.saveState(); err != nil {
		return nil, err
	}
	return m.Status()
}

func (m *Manager) detectUplinkInterface() string {
	if out, err := m.Run(context.Background(), "ip", []string{"-4", "route", "show", "default"}, CommandOptions{Timeout: 5 * time.Second}); err == nil {
		if match := defaultRouteDevRe.FindStringSubmatch(out); match != nil && !virtualIfaceRe.MatchString(match[1]) {
			return match[1]
		}
	}
	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			if virtualIfaceRe.MatchString(iface.Name) {
				continue
			}
			addrs, _ := iface.Addrs()
			for _, a := range addrs {
				if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.To4() != nil && !ipNet.IP.IsLoopback() {
					return iface.Name
				}
			}
		}
	}
	return ""
}

func (m *Manager) systemDNSServers() []string {
	raw, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return []string{}
	}
	out := []string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if match := nameserverLineRe.FindStringSubmatch(line); match != nil {
			if !strings.HasPrefix(match[1], "127.") {
				out = append(out, match[1])
				if len(out) >= 4 {
					break
				}
			}
		}
	}
	return out
}

func (m *Manager) mountOptions(file string) string {
	if file == "" {
		return ""
	}
	out, err := m.Run(context.Background(), "findmnt", []string{"-no", "OPTIONS", "--target", file}, CommandOptions{Timeout: 5 * time.Second})
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.Split(out, "\n")[0])
}

// SetTun toggles enhanced TUN mode with verification and automatic rollback on failure.
func (m *Manager) SetTun(enabled bool, auth AuthInput) (map[string]any, error) {
	if m.closed {
		return nil, fail("管理服务正在停止", http.StatusServiceUnavailable)
	}
	prevTun := m.State.TunEnabled
	if m.CoreState != "running" && m.CoreState != "starting" {
		if prevTun != enabled {
			m.State.TunEnabled = enabled
			_ = m.saveState()
		}
		if enabled {
			m.Log("info", "已开启增强模式（TUN），启动 Core 后生效", "app")
		} else {
			m.Log("info", "已关闭增强模式（TUN）", "app")
		}
		return m.Status()
	}
	if enabled && !m.serviceHelperReady() {
		if auth.Password == "" {
			return nil, fail("服务模式未初始化：缺少 root 拥有的 core-caps helper，请先完成管理员授权", http.StatusServiceUnavailable)
		}
		if _, err := m.InitializeServiceMode(auth); err != nil {
			return nil, err
		}
	}
	before := m.tunStatus()
	if enabled && prevTun && before.Active {
		return m.Status()
	}
	if !enabled && !prevTun && !before.Configured {
		return m.Status()
	}

	m.State.TunEnabled = enabled
	_ = m.saveState()
	label := "关闭增强模式"
	if enabled {
		label = "开启增强模式"
	}
	m.opMu.Lock()
	applyErr := m.withPreparation(label, applySteps, func() error {
		if err := m.assertNoJob(); err != nil {
			return err
		}
		active, err := m.Config.ReadActive()
		if err != nil {
			return err
		}
		if _, err := m.ValidateConfig(active.Source, "default"); err != nil {
			return err
		}
		m.stopInternal()
		_, err = m.startInternal(auth, false)
		return err
	})
	m.opMu.Unlock()
	if applyErr != nil {
		m.State.TunEnabled = prevTun
		_ = m.saveState()
		m.opMu.Lock()
		_, _ = m.startInternal(AuthInput{}, false)
		m.opMu.Unlock()
		return nil, fail("切换增强模式失败，已恢复原状态："+applyErr.Error(), http.StatusBadRequest)
	}
	if enabled {
		after := m.tunStatus()
		for i := 0; i < 10 && !after.Active; i++ {
			time.Sleep(200 * time.Millisecond)
			after = m.tunStatus()
		}
		if !after.Active {
			m.State.TunEnabled = prevTun
			_ = m.saveState()
			m.opMu.Lock()
			m.stopInternal()
			_, rbErr := m.startInternal(AuthInput{}, false)
			m.opMu.Unlock()
			suffix := "；已恢复原开关状态"
			if rbErr != nil {
				suffix = "；恢复原设置也失败：" + rbErr.Error()
			}
			reason := after.Message
			if reason == "" {
				reason = "未发现 TUN 网卡"
			}
			msg := "增强模式未生效：" + reason + suffix
			m.Log("error", msg, "app")
			return nil, fail(msg, http.StatusInternalServerError)
		}
	}
	if enabled {
		m.Log("info", "已开启增强模式（TUN）", "app")
	} else {
		m.Log("info", "已关闭增强模式（TUN）", "app")
	}
	return m.Status()
}

// SetSettingsInput captures partial settings updates from POST /api/settings/save.
type SetSettingsInput struct {
	AutoStart            *bool   `json:"autoStart"`
	AutoRestart          *bool   `json:"autoRestart"`
	MixedPort            *int    `json:"mixedPort"`
	HTTPPort             *int    `json:"httpPort"`
	SocksPort            *int    `json:"socksPort"`
	AllowLan             *bool   `json:"allowLan"`
	LogLevel             *string `json:"logLevel"`
	LogRetentionDays     *int    `json:"logRetentionDays"`
	Channel              *string `json:"channel"`
	GitHubMirror         *string `json:"githubMirror"`
	DelayTestURL         *string `json:"delayTestUrl"`
	UserAgentSuffix      *string `json:"userAgentSuffix"`
	DelayIntervalMinutes *int    `json:"delayIntervalMinutes"`
	DelayConcurrency     *int    `json:"delayConcurrency"`
	UnifiedDelay         *bool   `json:"unifiedDelay"`
	TCPConcurrent        *bool   `json:"tcpConcurrent"`
}

// SetSettings validates, saves, and applies application/network/health settings.
func (m *Manager) SetSettings(input SetSettingsInput, auth AuthInput) (map[string]any, error) {
	prev := m.State
	next := m.State
	checkPort := func(port int, label string, allowZero bool) error {
		min := 1
		if allowZero {
			min = 0
		}
		if port < min || port > 65535 {
			return fail(label+"必须是 1–65535 的整数", http.StatusBadRequest)
		}
		return nil
	}
	if input.AutoStart != nil {
		next.AutoStart = *input.AutoStart
	}
	if input.AutoRestart != nil {
		next.AutoRestart = *input.AutoRestart
	}
	if input.MixedPort != nil {
		if err := checkPort(*input.MixedPort, "混合端口", false); err != nil {
			return nil, err
		}
		next.MixedPort = *input.MixedPort
	}
	if input.HTTPPort != nil {
		if err := checkPort(*input.HTTPPort, "HTTP 端口", true); err != nil {
			return nil, err
		}
		next.HTTPPort = *input.HTTPPort
	}
	if input.SocksPort != nil {
		if err := checkPort(*input.SocksPort, "SOCKS 端口", true); err != nil {
			return nil, err
		}
		next.SocksPort = *input.SocksPort
	}
	if input.AllowLan != nil {
		next.AllowLan = *input.AllowLan
	}
	if next.HTTPPort > 0 && next.HTTPPort == next.MixedPort {
		return nil, fail("HTTP 端口不能与混合端口相同", http.StatusBadRequest)
	}
	if next.SocksPort > 0 && (next.SocksPort == next.MixedPort || next.SocksPort == next.HTTPPort) {
		return nil, fail("SOCKS 端口不能与其他端口相同", http.StatusBadRequest)
	}
	if input.LogLevel != nil {
		if !coreLogLevels[*input.LogLevel] {
			return nil, fail("日志级别无效", http.StatusBadRequest)
		}
		next.LogLevel = *input.LogLevel
	}
	if input.LogRetentionDays != nil {
		if *input.LogRetentionDays < 1 || *input.LogRetentionDays > 365 {
			return nil, fail("日志保存天数必须是 1–365 天", http.StatusBadRequest)
		}
		next.LogRetentionDays = *input.LogRetentionDays
	}
	if input.Channel != nil {
		if _, err := ChannelConfig(*input.Channel); err != nil {
			return nil, err
		}
		if *input.Channel != m.State.Channel {
			next.Channel = *input.Channel
			m.Available = AvailableCatalog{Channel: *input.Channel, Entries: []CoreCatalogEntry{}}
			_ = AtomicJSON(m.AvailableFile, m.Available, 0o600)
		}
	}
	if input.GitHubMirror != nil {
		mirror := strings.TrimSpace(*input.GitHubMirror)
		if mirror != "" && NormalizeMirror(mirror) == "" {
			return nil, fail("GitHub 加速地址无效，需要 http(s) URL", http.StatusBadRequest)
		}
		next.GitHubMirror = mirror
	}
	if input.DelayTestURL != nil {
		u, err := url.Parse(strings.TrimSpace(*input.DelayTestURL))
		if err != nil || u.Host == "" {
			return nil, fail("测速网址无效", http.StatusBadRequest)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return nil, fail("测速网址只支持 HTTP/HTTPS", http.StatusBadRequest)
		}
		next.DelayTestURL = u.String()
	}
	if input.UserAgentSuffix != nil {
		ua, err := NormalizeUserAgentSuffix(*input.UserAgentSuffix)
		if err != nil {
			return nil, err
		}
		next.UserAgentSuffix = ua
	}
	if input.DelayIntervalMinutes != nil {
		if *input.DelayIntervalMinutes < 0 || *input.DelayIntervalMinutes > 1440 {
			return nil, fail("定时测速间隔必须是 0–1440 分钟", http.StatusBadRequest)
		}
		next.DelayIntervalMinutes = *input.DelayIntervalMinutes
		m.lastDelayAt = 0
	}
	if input.DelayConcurrency != nil {
		if *input.DelayConcurrency < 1 || *input.DelayConcurrency > 20 {
			return nil, fail("测速并发数必须是 1–20", http.StatusBadRequest)
		}
		next.DelayConcurrency = *input.DelayConcurrency
	}
	if input.UnifiedDelay != nil {
		next.UnifiedDelay = *input.UnifiedDelay
	}
	if input.TCPConcurrent != nil {
		next.TCPConcurrent = *input.TCPConcurrent
	}
	if input.MixedPort != nil || input.HTTPPort != nil || input.SocksPort != nil || input.AllowLan != nil {
		next.NetworkManaged = true
	}

	logLevelChanged := next.LogLevel != prev.LogLevel
	retentionChanged := next.LogRetentionDays != prev.LogRetentionDays
	healthChanged := next.UnifiedDelay != prev.UnifiedDelay || next.TCPConcurrent != prev.TCPConcurrent
	networkChanged := next.MixedPort != prev.MixedPort || next.HTTPPort != prev.HTTPPort || next.SocksPort != prev.SocksPort || next.AllowLan != prev.AllowLan

	m.State = next
	if err := m.saveState(); err != nil {
		return nil, err
	}
	if retentionChanged && m.Logs != nil {
		m.Logs.SetRetentionDays(next.LogRetentionDays)
		_, _ = m.Logs.PruneOlderThan(next.LogRetentionDays)
	}
	if (networkChanged || healthChanged) && (m.CoreState == "running" || m.CoreState == "starting") {
		m.opMu.Lock()
		m.stopInternal()
		_, startErr := m.startInternal(auth, false)
		m.opMu.Unlock()
		if startErr != nil {
			m.State = prev
			_ = m.saveState()
			m.opMu.Lock()
			_, _ = m.startInternal(AuthInput{}, false)
			m.opMu.Unlock()
			return nil, fail("应用网络设置失败，已恢复原设置："+startErr.Error(), http.StatusBadRequest)
		}
	} else if logLevelChanged && m.CoreState == "running" {
		target := next.LogLevel
		if target == "silent" {
			target = "warning"
		}
		if err := m.controller().PatchConfigs(context.Background(), map[string]any{"log-level": target}); err != nil {
			m.Log("warning", "更新 Core 日志级别失败，将在下次启动生效："+err.Error(), "app")
		}
	}
	m.Log("info", "已保存设置", "app")
	return m.Status()
}

func (m *Manager) managedKeysFor(info ConfigInfo) []string {
	out := []string{
		"external-controller-unix", "secret", "log-level",
		"mixed-port", "port", "socks-port", "allow-lan",
		"unified-delay", "tcp-concurrent", "mode", "tun",
	}
	extras := []string{"external-controller", "external-controller-tls", "external-controller-pipe", "external-ui", "external-ui-url", "external-ui-name"}
	for _, k := range extras {
		if containsString(info.Keys, k) {
			out = append(out, k)
		}
	}
	return out
}

func (m *Manager) configSummary() map[string]any {
	active, errA := m.Config.ReadActive()
	def, errD := m.Config.ReadDefault()
	if errA != nil || errD != nil {
		errMsg := ""
		if errA != nil {
			errMsg = errA.Error()
		} else {
			errMsg = errD.Error()
		}
		allowLan := m.State.AllowLan
		return map[string]any{
			"activeKind":           "default",
			"activeSubscriptionId": "",
			"activeName":           "默认配置",
			"defaultKind":          "error",
			"defaultUpdatedAt":     "",
			"defaultSize":          0,
			"updatedAt":            "",
			"kind":                 "error",
			"subscriptionId":       "",
			"size":                 0,
			"info": ConfigInfo{
				Ports:      map[string]int{},
				Mode:       m.State.Mode,
				AllowLan:   &allowLan,
				LogLevel:   m.State.LogLevel,
				Keys:       []string{},
				TunEnabled: m.State.TunEnabled,
			},
			"managedKeys": []string{},
			"error":       errMsg,
		}
	}
	kind := def.Kind
	if active.Kind == "subscription" {
		kind = "subscription"
	}
	return map[string]any{
		"activeKind":           active.Kind,
		"activeSubscriptionId": active.SubscriptionID,
		"activeName":           active.Name,
		"defaultKind":          def.Kind,
		"defaultUpdatedAt":     def.UpdatedAt,
		"defaultSize":          def.Size,
		"updatedAt":            active.UpdatedAt,
		"kind":                 kind,
		"subscriptionId":       active.SubscriptionID,
		"size":                 active.Size,
		"info":                 m.effectiveInfo(active.Info),
		"managedKeys":          m.managedKeysFor(active.Info),
	}
}

func (m *Manager) versionSummary() map[string]any {
	installed := []map[string]any{}
	if entries, err := os.ReadDir(m.InstalledDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
				continue
			}
			if found := m.findEntry(e.Name()); found != nil {
				chLabel := found.ChannelLabel
				if chLabel == "" {
					if ch, ok := Channels[found.Channel]; ok {
						chLabel = ch.Label
					}
				}
				installed = append(installed, map[string]any{
					"id":           found.ID,
					"version":      found.Version,
					"channel":      found.Channel,
					"channelLabel": chLabel,
					"typeLabel":    coreTypeLabel(found.Channel),
					"arch":         found.Arch,
					"size":         found.Size,
					"installedAt":  found.InstalledAt,
					"active":       found.ID == m.ActiveID,
					"embedded":     false,
				})
			} else {
				installed = append(installed, map[string]any{"id": e.Name(), "invalid": true, "active": false, "embedded": false})
			}
		}
	}
	sort.Slice(installed, func(i, j int) bool {
		ai := installed[i]["active"] == true
		aj := installed[j]["active"] == true
		if ai != aj {
			return ai
		}
		si, _ := installed[i]["installedAt"].(string)
		sj, _ := installed[j]["installedAt"].(string)
		return si > sj
	})

	embedded := []map[string]any{}
	if m.EmbeddedEntry != nil {
		embedded = append(embedded, map[string]any{
			"id":        m.EmbeddedEntry.ID,
			"version":   m.EmbeddedEntry.Version,
			"arch":      m.EmbeddedEntry.Arch,
			"typeLabel": "稳定版",
			"channel":   "builtin",
			"active":    m.EmbeddedEntry.ID == m.ActiveID,
			"embedded":  true,
		})
	}
	channels := make([]map[string]any, 0, len(ChannelOrder))
	for _, id := range ChannelOrder {
		ch := Channels[id]
		channels = append(channels, map[string]any{"id": ch.ID, "label": ch.Label, "risk": ch.Risk})
	}
	avail := m.Available.Entries
	if avail == nil {
		avail = []CoreCatalogEntry{}
	}
	return map[string]any{
		"activeId":           m.ActiveID,
		"previousId":         m.PreviousID,
		"embedded":           embedded,
		"installed":          installed,
		"available":          avail,
		"availableChannel":   m.Available.Channel,
		"availableCheckedAt": m.Available.CheckedAt,
		"availableError":     m.Available.Error,
		"availableFallback":  m.Available.Fallback,
		"channel":            m.State.Channel,
		"channels":           channels,
		"supportedArch":      archName(m.Arch),
	}
}

func (m *Manager) refreshSummary() {
	if m.CoreState != "running" {
		return
	}
	now := m.Now()
	if now-m.summaryAt < 2000 {
		return
	}
	m.summaryAt = now
	go func() {
		client := m.controller()
		if data, err := client.Memory(context.Background()); err == nil {
			if f, ok := data["inuse"].(float64); ok && f > 0 {
				m.mu.Lock()
				m.Memory = int64(f)
				m.mu.Unlock()
			} else {
				m.refreshMemory()
			}
		} else {
			m.refreshMemory()
		}
		if cfg, err := client.Configs(context.Background()); err == nil {
			if mode, ok := cfg["mode"].(string); ok {
				m.mu.Lock()
				m.RuntimeMode = mode
				m.mu.Unlock()
			}
		}
	}()
}

func (m *Manager) refreshMemory() {
	m.mu.Lock()
	pid := 0
	if m.core != nil {
		pid = m.core.PID()
	}
	m.mu.Unlock()
	if pid <= 0 {
		m.mu.Lock()
		m.Memory = 0
		m.mu.Unlock()
		return
	}
	if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)); err == nil {
		if match := vmRSSRe.FindSubmatch(raw); match != nil {
			if kb, err := strconv.ParseInt(string(match[1]), 10, 64); err == nil {
				m.mu.Lock()
				m.Memory = kb * 1024
				m.mu.Unlock()
			}
		}
	}
}

// Status returns the complete status payload for GET /api/status.
func (m *Manager) Status() (map[string]any, error) {
	m.refreshSummary()
	cfg := m.configSummary()
	cfgInfo, _ := cfg["info"].(ConfigInfo)
	active := m.findEntry(m.ActiveID)
	supported := m.PlatformSupported()
	allowLan := cfgInfo.AllowLan != nil && *cfgInfo.AllowLan
	mode := firstNonEmpty(m.RuntimeMode, cfgInfo.Mode, "rule")

	m.mu.Lock()
	coreState := m.CoreState
	pid := 0
	if m.core != nil {
		pid = m.core.PID()
	}
	startedAt := m.StartedAt
	coreVer := m.CoreVersion
	coreFlavor := m.CoreFlavorName
	traffic := m.Traffic
	connCount := m.ConnectionCount
	mem := m.Memory
	lastErr := m.LastError
	m.mu.Unlock()

	var coreConn map[string]any
	if coreState == "running" {
		startedStr := ""
		uptime := int64(0)
		if startedAt > 0 {
			startedStr = time.UnixMilli(startedAt).UTC().Format("2006-01-02T15:04:05.000Z")
			uptime = clampPos(time.Now().UnixMilli() - startedAt)
		}
		coreConn = map[string]any{
			"state":       coreState,
			"running":     true,
			"pid":         pid,
			"startedAt":   startedStr,
			"uptimeMs":    uptime,
			"version":     coreVer,
			"flavor":      coreFlavor,
			"mode":        mode,
			"logLevel":    m.State.LogLevel,
			"allowLan":    allowLan,
			"ports":       cfgInfo.Ports,
			"traffic":     traffic,
			"cumulative":  m.TrafficStat.Cumulative(),
			"connections": connCount,
			"memory":      mem,
		}
	} else {
		coreConn = map[string]any{
			"state":       coreState,
			"running":     false,
			"pid":         0,
			"startedAt":   "",
			"uptimeMs":    0,
			"version":     "",
			"flavor":      "",
			"mode":        mode,
			"logLevel":    m.State.LogLevel,
			"allowLan":    allowLan,
			"ports":       cfgInfo.Ports,
			"traffic":     TrafficSample{},
			"cumulative":  m.TrafficStat.Cumulative(),
			"connections": 0,
			"memory":      0,
		}
	}
	activeLabel, activeVer, activeChannel := "", "", ""
	activeEmbedded := false
	if active != nil {
		activeLabel = active.Label
		activeVer = active.Version
		activeChannel = active.Channel
		activeEmbedded = active.Kind == "embedded"
	}
	coreConn["activeId"] = m.ActiveID
	coreConn["activeLabel"] = activeLabel
	coreConn["activeVersion"] = activeVer
	coreConn["activeTypeLabel"] = coreTypeLabel(activeChannel)
	coreConn["activeEmbedded"] = activeEmbedded
	coreConn["channel"] = m.State.Channel
	coreConn["supported"] = supported
	coreConn["autoRestart"] = m.State.AutoRestart
	coreConn["lastError"] = lastErr

	proxyState := m.systemProxyState()
	tunState := m.tunStatus()
	return map[string]any{
		"version":  m.Version,
		"platform": map[string]any{"os": m.Platform, "arch": m.Arch, "supported": supported},
		"environment": map[string]any{
			"systemProxy":         proxyState.Enabled,
			"systemProxyDesired":  m.State.AutoSystemProxy,
			"systemProxyManaged":  true,
			"systemProxyWritable": m.systemProxyWritable(),
			"tunEnabled":          tunState.Active,
			"tunDesired":          tunState.Configured,
			"tunConfigured":       tunState.Configured,
			"tunActive":           tunState.Active,
			"tunDevice":           tunState.Device,
			"tunMessage":          tunState.Message,
			"tunDevicePresent":    tunState.TunDevicePresent,
			"tunCapability":       tunState.Capability.CapNetAdmin,
		},
		"core": coreConn,
		"settings": map[string]any{
			"autoStart":            m.State.AutoStart,
			"autoRestart":          m.State.AutoRestart,
			"logLevel":             m.State.LogLevel,
			"logRetentionDays":     m.State.LogRetentionDays,
			"channel":              m.State.Channel,
			"mixedPort":            m.State.MixedPort,
			"httpPort":             m.State.HTTPPort,
			"socksPort":            m.State.SocksPort,
			"allowLan":             m.State.AllowLan,
			"githubMirror":         m.State.GitHubMirror,
			"userAgentSuffix":      m.State.UserAgentSuffix,
			"userAgentPrefix":      m.UserAgentPrefixText(),
			"userAgent":            m.UserAgent(),
			"delayIntervalMinutes": m.State.DelayIntervalMinutes,
			"delayTestUrl":         m.State.DelayTestURL,
			"delayConcurrency":     m.State.DelayConcurrency,
			"unifiedDelay":         m.State.UnifiedDelay,
			"tcpConcurrent":        m.State.TCPConcurrent,
		},
		"logs":          m.LogsStats(),
		"config":        cfg,
		"versions":      m.versionSummary(),
		"subscriptions": m.Config.ListSubscriptions(),
		"job":           m.JobSnapshot(),
		"preparation":   m.PreparationSnapshot(),
		"readiness":     m.DataReadiness(),
	}, nil
}

// LogsStats returns current log disk usage.
func (m *Manager) LogsStats() LogStats {
	if m.Logs == nil {
		return LogStats{RetentionDays: m.State.LogRetentionDays}
	}
	return m.Logs.Stats()
}

// ClearLogs clears all logs or prunes logs older than 7d / 15d.
func (m *Manager) ClearLogs(scope string) (map[string]any, error) {
	if scope == "" {
		scope = "all"
	}
	if scope != "all" && scope != "7d" && scope != "15d" {
		return nil, fail("日志清除范围无效", http.StatusBadRequest)
	}
	if m.Logs == nil {
		return map[string]any{"scope": scope, "removedFiles": 0, "removedLines": 0, "stats": m.LogsStats()}, nil
	}
	var res LogClearResult
	if scope == "all" {
		res = m.Logs.ClearAll()
	} else {
		days := 7
		if scope == "15d" {
			days = 15
		}
		var err error
		res, err = m.Logs.PruneOlderThan(days)
		if err != nil {
			return nil, err
		}
	}
	return map[string]any{"scope": scope, "removedFiles": res.RemovedFiles, "removedLines": res.RemovedLines, "stats": res.Stats}, nil
}

func (m *Manager) loadTrafficStats() {
	m.statsDirty = false
	m.lastStatsFlush = m.Now()
	info, err := os.Stat(m.StatsFile)
	if err != nil {
		return
	}
	if info.IsDir() || info.Size() > 2*1024*1024 {
		m.Log("warning", "流量统计文件异常或过大，已从空统计开始", "app")
		return
	}
	var snap StatsSnapshot
	if ok, err := ReadJSON(m.StatsFile, &snap); err != nil || !ok {
		return
	}
	if !m.TrafficStat.Load(snap) {
		m.Log("warning", "流量统计文件版本不受支持，已从空统计开始", "app")
	}
}

func (m *Manager) flushTrafficStats() {
	m.mu.Lock()
	if !m.statsDirty {
		m.mu.Unlock()
		return
	}
	m.statsDirty = false
	m.mu.Unlock()
	if err := AtomicJSON(m.StatsFile, m.TrafficStat.Snapshot(), 0o600); err != nil {
		m.mu.Lock()
		m.statsDirty = true
		m.mu.Unlock()
		m.Log("warning", "保存流量统计失败："+err.Error(), "app")
	}
}

func (m *Manager) startTrafficSampling() {
	stop := make(chan struct{})
	m.trafficStop = stop
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				m.sampleTraffic(false)
			}
		}
	}()
}

func (m *Manager) loadTrafficTopology() {
	now := m.Now()
	m.mu.Lock()
	if m.topology != nil && now-m.topologyAt < 60000 {
		m.mu.Unlock()
		return
	}
	m.topologyAt = now
	m.mu.Unlock()

	data, err := m.Proxies(context.Background())
	if err != nil {
		return
	}
	groups := map[string]bool{}
	if gList, ok := data["groups"].([]map[string]any); ok {
		for _, g := range gList {
			if name, ok := g["name"].(string); ok {
				groups[name] = true
			}
		}
	}
	nodes := map[string]bool{}
	builtinTypes := map[string]bool{"Direct": true, "Reject": true, "RejectDrop": true, "Pass": true, "Compatible": true}
	if pMap, ok := data["proxies"].(map[string]map[string]any); ok {
		for name, val := range pMap {
			typ, _ := val["type"].(string)
			if !groups[name] && !builtinTypes[typ] {
				nodes[name] = true
			}
		}
	}
	providers := map[string]string{}
	if pList, ok := data["providers"].([]map[string]any); ok {
		for _, p := range pList {
			pName, _ := p["name"].(string)
			if list, ok := p["proxies"].([]string); ok {
				for _, nodeName := range list {
					if _, exists := providers[nodeName]; !exists {
						providers[nodeName] = pName
					}
				}
			}
		}
	}
	m.mu.Lock()
	m.topology = &TrafficTopology{Groups: groups, Nodes: nodes, Providers: providers}
	m.mu.Unlock()
}

func (m *Manager) sampleTraffic(force bool) {
	m.mu.Lock()
	if (m.closed && !force) || m.statsBusy || m.CoreState != "running" || m.core == nil {
		m.mu.Unlock()
		return
	}
	m.statsBusy = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.statsBusy = false
		m.mu.Unlock()
	}()

	m.loadTrafficTopology()
	data, err := m.controller().Connections(context.Background())
	if err != nil {
		return
	}
	m.mu.Lock()
	if m.CoreState != "running" || m.core == nil {
		m.mu.Unlock()
		return
	}
	topo := m.topology
	prevSamples := m.connSamples
	m.mu.Unlock()

	rawItems, _ := data["connections"].([]any)
	next := make(map[string]ByteTotals, len(rawItems))
	deltas := make([]ConnectionDelta, 0, len(rawItems))
	for _, raw := range rawItems {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		id, _ := item["id"].(string)
		if id == "" {
			continue
		}
		upF, _ := item["upload"].(float64)
		downF, _ := item["download"].(float64)
		up, down := clampPos(int64(upF)), clampPos(int64(downF))
		next[id] = ByteTotals{Up: up, Down: down}
		var dUp, dDown int64
		if prev, ok := prevSamples[id]; ok {
			dUp = clampPos(up - prev.Up)
			dDown = clampPos(down - prev.Down)
		} else {
			dUp, dDown = up, down
		}
		if dUp == 0 && dDown == 0 {
			continue
		}
		var chains []string
		if rawChains, ok := item["chains"].([]any); ok {
			for _, c := range rawChains {
				if cs, ok := c.(string); ok {
					chains = append(chains, cs)
				}
			}
		}
		cls := ClassifyChains(chains, topo)
		deltas = append(deltas, ConnectionDelta{
			Up: dUp, Down: dDown, Kind: cls.Kind, Groups: cls.Groups, Node: cls.Node, Provider: cls.Provider,
		})
	}
	upTotalF, _ := data["uploadTotal"].(float64)
	downTotalF, _ := data["downloadTotal"].(float64)
	session := ByteTotals{Up: clampPos(int64(upTotalF)), Down: clampPos(int64(downTotalF))}

	m.mu.Lock()
	m.connSamples = next
	m.ConnectionCount = len(rawItems)
	m.SessionTotals = session
	m.mu.Unlock()

	if !m.TrafficStat.AddSample(session, deltas, m.Now()) {
		return
	}
	m.mu.Lock()
	m.statsDirty = true
	shouldFlush := m.Now()-m.lastStatsFlush >= 30000
	if shouldFlush {
		m.lastStatsFlush = m.Now()
	}
	m.mu.Unlock()
	if shouldFlush {
		m.flushTrafficStats()
	}
}

func (m *Manager) startScheduler() {
	stop := make(chan struct{})
	m.schedulerStop = stop
	now := m.Now()
	m.lastDelayAt = now
	m.lastLogPruneAt = now
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				m.runScheduledTasks()
			}
		}
	}()
}

func (m *Manager) runScheduledTasks() {
	if m.closed {
		return
	}
	m.runScheduledSubscriptions()
	if m.State.DelayIntervalMinutes > 0 && m.CoreState == "running" && m.Now()-m.lastDelayAt >= int64(m.State.DelayIntervalMinutes)*60000 {
		m.lastDelayAt = m.Now()
		if _, err := m.DelayAll(context.Background()); err != nil {
			m.Log("warning", "定时测速失败："+err.Error(), "app")
		}
	}
	if m.State.DataAutoUpdate && m.State.DataIntervalHours > 0 {
		var latest int64
		for _, v := range m.State.DataUpdatedAt {
			if t, err := time.Parse(time.RFC3339, v); err == nil && t.UnixMilli() > latest {
				latest = t.UnixMilli()
			}
		}
		if latest == 0 || m.Now()-latest >= int64(m.State.DataIntervalHours)*3600000 {
			if _, err := m.SyncAllData(context.Background(), true); err != nil {
				m.Log("warning", "定时更新外部数据失败："+err.Error(), "app")
			}
		}
	}
	if m.Logs != nil && m.Now()-m.lastLogPruneAt >= 6*3600000 {
		m.lastLogPruneAt = m.Now()
		if _, err := m.Logs.PruneOlderThan(m.State.LogRetentionDays); err != nil {
			m.Log("warning", "定时清理过期日志失败："+err.Error(), "app")
		}
	}
}

func (m *Manager) runScheduledSubscriptions() {
	m.mu.Lock()
	if m.closed || m.schedulerBusy {
		m.mu.Unlock()
		return
	}
	m.schedulerBusy = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.schedulerBusy = false
		m.mu.Unlock()
	}()
	subs := append([]SubscriptionRecord(nil), m.Config.Subscriptions...)
	for _, item := range subs {
		if item.IntervalHours <= 0 {
			continue
		}
		lastStr := firstNonEmpty(item.UpdatedAt, item.AttemptedAt, item.CreatedAt)
		if t, err := time.Parse(time.RFC3339, lastStr); err == nil {
			if m.Now()-t.UnixMilli() < int64(item.IntervalHours)*3600000 {
				continue
			}
		}
		if res, err := m.UpdateSubscription(context.Background(), item.ID, true); err != nil {
			m.Log("warning", fmt.Sprintf("定时更新订阅 %s 失败：%s", item.Name, err.Error()), "app")
		} else if res["reapplied"] == true {
			m.Log("info", fmt.Sprintf("定时更新订阅 %s 完成并已自动重新应用", item.Name), "app")
		} else if res["skipped"] != true {
			m.Log("info", fmt.Sprintf("定时更新订阅 %s 完成", item.Name), "app")
		}
	}
}
