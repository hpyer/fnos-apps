package clash

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

func (m *Manager) ensureEmbedded() *CoreEntry {
	arch := archName(m.Arch)
	metaPath := filepath.Join(m.AppRoot, "cores", "core-versions.json")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		if os.IsNotExist(err) {
			m.Log("warning", "应用包没有内置 Core 元数据，将只能使用已安装版本", "app")
			return nil
		}
		return nil
	}
	var meta struct {
		Version string `json:"version"`
		Tag     string `json:"tag"`
		Source  string `json:"source"`
		License string `json:"license"`
		Assets  map[string]struct {
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		} `json:"assets"`
		Geodata struct {
			Files map[string]any `json:"files"`
		} `json:"geodata"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		m.Log("error", "内置 Core 元数据不完整", "app")
		return nil
	}
	var rawMap map[string]any
	_ = json.Unmarshal(raw, &rawMap)
	m.PackageMeta = rawMap
	if arch == "" {
		return nil
	}
	asset, ok := meta.Assets[arch]
	if !ok || !sha256Hex64Re.MatchString(asset.SHA256) || asset.Size <= 0 {
		m.Log("error", "内置 Core 元数据不完整", "app")
		return nil
	}
	version := firstNonEmpty(meta.Version, meta.Tag)
	if !stableTagRe.MatchString(version) {
		m.Log("error", "内置 Core 版本号无效", "app")
		return nil
	}
	dir := filepath.Join(m.EmbeddedDir, fmt.Sprintf("%s-%s", version, arch))
	bin := filepath.Join(dir, "mihomo")
	markerFile := filepath.Join(dir, "installed.json")
	var marker struct {
		Version      string `json:"version"`
		Arch         string `json:"arch"`
		SHA256       string `json:"sha256"`
		Size         int64  `json:"size"`
		BinarySHA256 string `json:"binarySha256"`
		ExtractedAt  string `json:"extractedAt"`
		Source       string `json:"source"`
		License      string `json:"license"`
	}
	hasMarker, _ := ReadJSON(markerFile, &marker)
	binExists, _ := PathExists(bin)
	if !hasMarker || marker.SHA256 != asset.SHA256 || marker.Size != asset.Size || !binExists {
		archive := filepath.Join(m.AppRoot, "cores", arch, "mihomo.gz")
		if ok, _ := PathExists(archive); !ok {
			m.Log("error", fmt.Sprintf("应用包缺少内置 %s Core", arch), "app")
			return nil
		}
		if err := EnsureDir(dir, 0o700); err != nil {
			m.Log("error", "释放内置 Core 失败："+err.Error(), "app")
			return nil
		}
		m.Log("info", fmt.Sprintf("正在释放内置 Core %s（%s）", version, arch), "app")
		if _, err := ExtractGzip(context.Background(), archive, bin, ExtractOptions{
			ExpectedSHA256: asset.SHA256,
			ExpectedSize:   asset.Size,
			Arch:           arch,
			Mode:           0o555,
		}); err != nil {
			m.Log("error", "释放内置 Core 失败："+err.Error(), "app")
			return nil
		}
		binHash, _ := HashFile(bin)
		marker.Version = version
		marker.Arch = arch
		marker.SHA256 = asset.SHA256
		marker.Size = asset.Size
		marker.BinarySHA256 = binHash
		marker.ExtractedAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
		marker.Source = meta.Source
		marker.License = meta.License
		_ = AtomicJSON(markerFile, marker, 0o600)
		if entries, err := os.ReadDir(m.EmbeddedDir); err == nil {
			keep := filepath.Base(dir)
			for _, e := range entries {
				if e.Name() != keep {
					_ = os.RemoveAll(filepath.Join(m.EmbeddedDir, e.Name()))
				}
			}
		}
	}
	return &CoreEntry{
		ID:           fmt.Sprintf("embedded-%s-%s", version, arch),
		Kind:         "embedded",
		Version:      version,
		Channel:      "builtin",
		Arch:         arch,
		Path:         bin,
		BinarySHA256: marker.BinarySHA256,
		SHA256:       asset.SHA256,
		Size:         asset.Size,
		Source:       firstNonEmpty(marker.Source, meta.Source, "https://github.com/MetaCubeX/mihomo"),
		License:      firstNonEmpty(marker.License, meta.License, "GPL-3.0"),
		Label:        "内置 " + version,
	}
}

func (m *Manager) findEntry(id string) *CoreEntry {
	if id == "" {
		return nil
	}
	if m.EmbeddedEntry != nil && id == m.EmbeddedEntry.ID {
		return m.EmbeddedEntry
	}
	if _, err := SafeID(id, "Core 版本标识"); err != nil {
		return nil
	}
	dir := filepath.Join(m.InstalledDir, id)
	var meta CoreEntry
	ok, err := ReadJSON(filepath.Join(dir, "metadata.json"), &meta)
	if err != nil || !ok || meta.ID != id || (meta.Arch != "x86_64" && meta.Arch != "arm64") {
		return nil
	}
	bin := filepath.Join(dir, "mihomo")
	if exists, _ := PathExists(bin); !exists {
		return nil
	}
	meta.Kind = "installed"
	meta.Path = bin
	if meta.Label == "" {
		meta.Label = firstNonEmpty(meta.Version, id)
	}
	return &meta
}

func (m *Manager) requireActiveEntry() (*CoreEntry, error) {
	if m.ActiveID == "" {
		return nil, fail("尚未选择 Core 版本", http.StatusConflict)
	}
	entry := m.findEntry(m.ActiveID)
	if entry == nil {
		return nil, fail("当前 Core 版本不可用，请在设置中重新选择版本", http.StatusConflict)
	}
	if entry.Arch != archName(m.Arch) {
		return nil, fail(fmt.Sprintf("当前 Core 架构 %s 与设备不匹配", entry.Arch), http.StatusConflict)
	}
	return entry, nil
}

func (m *Manager) validateCore(entry *CoreEntry) (string, string, error) {
	info, err := os.Stat(entry.Path)
	if err != nil || info.IsDir() || info.Size() < 1024 {
		return "", "", fail("Core 可执行文件异常", http.StatusBadRequest)
	}
	if entry.BinarySHA256 != "" {
		h, err := HashFile(entry.Path)
		if err != nil || h != entry.BinarySHA256 {
			return "", "", fail("Core 文件已被修改，请重新安装或恢复内置 Core", http.StatusBadRequest)
		}
	}
	fileArch := ELFArchitecture(entry.Path)
	wantArch := archName(m.Arch)
	if fileArch != wantArch {
		actual := fileArch
		if actual == "" {
			actual = "未知"
		}
		return "", "", fail(fmt.Sprintf("Core 架构不匹配：设备为 %s，文件为 %s", wantArch, actual), http.StatusBadRequest)
	}
	output, err := m.Run(context.Background(), entry.Path, []string{"-v"}, CommandOptions{Timeout: 10 * time.Second})
	if err != nil {
		return "", "", fail("Core 版本检测失败："+Redact(err.Error(), []string{m.State.ControllerSecret}), http.StatusBadRequest)
	}
	ver := ParseCoreVersion(output)
	if ver == "" {
		return "", "", fail("无法从 Core 输出中识别版本号", http.StatusBadRequest)
	}
	if entry.Version != "" && ver != strings.TrimPrefix(entry.Version, "v") {
		return "", "", fail(fmt.Sprintf("Core 实际版本 %s 与记录 %s 不一致", ver, entry.Version), http.StatusBadRequest)
	}
	flavor := firstNonEmpty(CoreFlavor(output), entry.ChannelLabel, "mihomo")
	return ver, flavor, nil
}

func (m *Manager) waitHealthy(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		m.mu.Lock()
		running := m.core != nil && m.core.Running()
		errMsg := m.LastError
		m.mu.Unlock()
		if !running {
			if errMsg != "" {
				return errors.New(errMsg)
			}
			return errors.New("Core 进程已退出")
		}
		if _, err := m.controller().Version(context.Background()); err == nil {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(250 * time.Millisecond)
	}
	if lastErr != nil {
		return fmt.Errorf("Core 健康检查超时：%s", lastErr.Error())
	}
	return errors.New("Core 健康检查超时")
}

func (m *Manager) startStreams() {
	m.stopStreams()
	ctx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	m.streamCancel = cancel
	logLevel := m.State.LogLevel
	m.mu.Unlock()
	if logLevel == "silent" {
		logLevel = "warning"
	}

	client := m.controller()
	go func() {
		for ctx.Err() == nil {
			_ = client.StreamLines(ctx, "/traffic", func(frame map[string]any) {
				up, okUp := frame["up"].(float64)
				down, okDown := frame["down"].(float64)
				if !okUp || !okDown {
					return
				}
				m.publishTraffic(TrafficSample{Up: clampPos(int64(up)), Down: clampPos(int64(down)), At: time.Now().UnixMilli()})
			})
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(1500 * time.Millisecond):
			}
		}
	}()
	go func() {
		for ctx.Err() == nil {
			_ = client.StreamLines(ctx, "/logs?level="+logLevel, func(frame map[string]any) {
				payload, ok := frame["payload"].(string)
				if !ok {
					return
				}
				typ, _ := frame["type"].(string)
				lvl := "info"
				switch typ {
				case "error":
					lvl = "error"
				case "warning", "warn":
					lvl = "warning"
				case "debug":
					lvl = "debug"
				}
				m.Log(lvl, payload, "core")
			})
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(1500 * time.Millisecond):
			}
		}
	}()
}

func (m *Manager) stopStreams() {
	m.mu.Lock()
	cancel := m.streamCancel
	m.streamCancel = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *Manager) coreSnapshot() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	pid := 0
	if m.core != nil {
		pid = m.core.PID()
	}
	return map[string]any{
		"state":     m.CoreState,
		"running":   m.CoreState == "running",
		"pid":       pid,
		"version":   m.CoreVersion,
		"startedAt": m.StartedAt,
	}
}

func (m *Manager) startInternal(auth AuthInput, fromAuto bool) (map[string]any, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, fail("管理服务正在停止", http.StatusServiceUnavailable)
	}
	if m.CoreState == "running" || (m.CoreState == "starting" && !fromAuto) {
		m.mu.Unlock()
		return m.coreSnapshot(), nil
	}
	m.mu.Unlock()

	if !m.PlatformSupported() {
		return nil, fail("本机预览无法启动 Linux Core，请在 fnOS 设备上使用。", http.StatusConflict)
	}
	m.Preparation.Step("core", "正在校验内核文件、摘要与架构")
	entry, err := m.requireActiveEntry()
	if err != nil {
		return nil, err
	}
	ver, flavor, err := m.validateCore(entry)
	if err != nil {
		return nil, err
	}
	active, err := m.Config.ReadActive()
	if err != nil {
		return nil, err
	}
	info := m.effectiveInfo(active.Info)
	if err := m.assertPortsFree(info); err != nil {
		return nil, err
	}
	if _, err := m.Config.WriteRuntime(m.RuntimeConfigPath, m.runtimeOptions(false), active.Source); err != nil {
		return nil, err
	}
	if _, err := m.applyCoreCapabilities(entry.Path, auth); err != nil && auth.Password != "" {
		return nil, err
	}
	if err := m.runConfigTest(entry, m.RuntimeConfigPath, active.Source); err != nil {
		return nil, err
	}
	_ = os.Remove(m.SocketPath)

	m.Preparation.Step("launch", "正在启动内核进程")
	m.mu.Lock()
	m.stopping = false
	m.CoreState = "starting"
	m.LastError = ""
	m.RuntimeMode = ""
	m.StartedAt = time.Now().UnixMilli()
	m.mu.Unlock()

	proc := NewCoreProcess(
		entry.Path,
		[]string{"-d", m.RuntimeDir, "-f", m.RuntimeConfigPath},
		m.RuntimeDir,
		map[string]string{"HOME": m.RuntimeDir, "SAFE_PATHS": m.RuntimeDir},
		func(line, level string) {
			msg := line
			var parsed struct {
				Payload string `json:"payload"`
			}
			if json.Unmarshal([]byte(line), &parsed) == nil && parsed.Payload != "" {
				msg = parsed.Payload
			}
			mapped := level
			if level != "error" && strings.Contains(strings.ToLower(msg), "warn") {
				mapped = "warning"
			}
			m.Log(mapped, msg, "core")
		},
		func(exitInfo CoreExitInfo) { m.handleCoreExit(exitInfo) },
	)
	m.mu.Lock()
	m.core = proc
	m.mu.Unlock()

	if err := proc.Start(); err != nil {
		m.mu.Lock()
		m.core = nil
		m.CoreState = "error"
		m.LastError = err.Error()
		m.mu.Unlock()
		return nil, fail("Core 启动失败："+err.Error(), http.StatusInternalServerError)
	}
	if err := m.waitHealthy(healthCheckTimeout); err != nil {
		m.mu.Lock()
		m.stopping = true
		m.mu.Unlock()
		proc.Stop(8 * time.Second)
		m.mu.Lock()
		m.core = nil
		m.CoreState = "error"
		m.LastError = err.Error()
		m.mu.Unlock()
		m.Log("error", "Core 启动失败："+err.Error(), "app")
		return nil, fail(err.Error(), http.StatusInternalServerError)
	}
	m.Preparation.Detail("内核已就绪，正在读取运行状态")
	if vData, err := m.controller().Version(context.Background()); err == nil {
		if vs, ok := vData["version"].(string); ok && vs != "" {
			ver = strings.TrimPrefix(vs, "v")
		}
	}
	rtMode := ""
	if cfgData, err := m.controller().Configs(context.Background()); err == nil {
		if ms, ok := cfgData["mode"].(string); ok {
			rtMode = ms
		}
	}
	m.mu.Lock()
	m.CoreVersion = ver
	m.CoreFlavorName = flavor
	m.RuntimeMode = rtMode
	m.CoreState = "running"
	m.restartAttempts = 0
	m.connSamples = make(map[string]ByteTotals)
	m.topology = nil
	m.topologyAt = 0
	m.mu.Unlock()

	m.refreshMemory()
	m.startStreams()
	m.TrafficStat.ResetSession()
	go m.sampleTraffic(false)

	if m.State.AutoSystemProxy {
		if _, err := m.applySystemProxy(true, auth); err != nil {
			m.Log("warning", "自动开启 NAS 系统代理失败："+err.Error(), "app")
		}
	}
	m.Log("info", fmt.Sprintf("Core 已启动：%s（%s）", entry.Label, ver), "app")
	return m.coreSnapshot(), nil
}

func (m *Manager) handleCoreExit(info CoreExitInfo) {
	m.mu.Lock()
	wasRunning := m.CoreState == "running" || m.CoreState == "starting"
	stopping := m.stopping || m.closed
	m.core = nil
	m.mu.Unlock()

	m.stopStreams()
	if stopping || !wasRunning {
		return
	}
	reason := fmt.Sprintf("Core 意外退出（%d）", info.Code)
	if info.Signal != "" {
		reason = fmt.Sprintf("Core 意外退出（%s）", info.Signal)
	}
	m.mu.Lock()
	m.CoreState = "error"
	m.connSamples = make(map[string]ByteTotals)
	m.topology = nil
	m.topologyAt = 0
	m.StartedAt = 0
	m.LastError = reason
	autoRestart := m.State.AutoRestart
	jobRunning := m.Job.State == "running"
	attempts := m.restartAttempts
	m.mu.Unlock()

	m.TrafficStat.ResetSession()
	m.flushTrafficStats()
	m.Log("error", reason, "app")

	if autoRestart && !jobRunning && attempts < maxRestartAttempts {
		delay := time.Duration(2*(1<<attempts)) * time.Second
		if delay > 30*time.Second {
			delay = 30 * time.Second
		}
		m.mu.Lock()
		m.restartAttempts++
		attemptNum := m.restartAttempts
		if m.restartTimer != nil {
			m.restartTimer.Stop()
		}
		m.restartTimer = time.AfterFunc(delay, func() {
			m.opMu.Lock()
			defer m.opMu.Unlock()
			err := m.withPreparation("自动重启内核", startSteps, func() error {
				_, e := m.startInternal(AuthInput{}, false)
				return e
			})
			if err != nil {
				m.mu.Lock()
				m.LastError = err.Error()
				m.mu.Unlock()
				m.Log("error", "自动重启失败："+err.Error(), "app")
			}
		})
		m.mu.Unlock()
		m.Log("warning", fmt.Sprintf("将在 %d 秒后自动重启 Core（第 %d 次）", int(delay.Seconds()), attemptNum), "app")
	}
}

func (m *Manager) stopInternal() {
	if m.CoreState == "running" {
		m.sampleTraffic(false)
	}
	m.mu.Lock()
	m.stopping = true
	if m.restartTimer != nil {
		m.restartTimer.Stop()
		m.restartTimer = nil
	}
	proc := m.core
	m.mu.Unlock()

	m.stopStreams()
	if proc != nil {
		proc.Stop(8 * time.Second)
	}
	m.mu.Lock()
	m.core = nil
	m.CoreState = "stopped"
	m.RuntimeMode = ""
	m.StartedAt = 0
	m.Traffic = TrafficSample{At: time.Now().UnixMilli()}
	m.ConnectionCount = 0
	m.Memory = 0
	m.connSamples = make(map[string]ByteTotals)
	m.topology = nil
	m.topologyAt = 0
	m.LastError = ""
	m.mu.Unlock()

	m.TrafficStat.ResetSession()
	m.flushTrafficStats()
	_ = os.Remove(m.SocketPath)
	m.Log("info", "Core 已停止", "app")
}

func (m *Manager) assertNoJob() error {
	m.mu.Lock()
	running := m.Job.State == "running"
	m.mu.Unlock()
	if running {
		return fail("已有 Core 操作进行中，请稍后再试", http.StatusConflict)
	}
	return nil
}

// StartCore starts the active mihomo core.
func (m *Manager) StartCore(auth AuthInput) (map[string]any, error) {
	m.mu.Lock()
	autoDone := m.autoStartDone
	starting := m.CoreState == "starting"
	m.mu.Unlock()
	if starting && autoDone != nil {
		<-autoDone
		return m.Status()
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	var snap map[string]any
	err := m.withPreparation("启动内核", startSteps, func() error {
		if err := m.assertNoJob(); err != nil {
			return err
		}
		var e error
		snap, e = m.startInternal(auth, false)
		return e
	})
	return snap, err
}

// StopCore stops the core and disables NAS system proxy.
func (m *Manager) StopCore() (map[string]any, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if err := m.assertNoJob(); err != nil {
		return nil, err
	}
	m.stopInternal()
	if _, err := m.applySystemProxy(false, AuthInput{}); err != nil {
		m.Log("warning", "停止 Core 后恢复系统代理失败："+err.Error(), "app")
	}
	return m.Status()
}

// RestartCore stops and restarts the core.
func (m *Manager) RestartCore(auth AuthInput) (map[string]any, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	var res map[string]any
	err := m.withPreparation("重启内核", startSteps, func() error {
		if err := m.assertNoJob(); err != nil {
			return err
		}
		m.stopInternal()
		if _, err := m.startInternal(auth, false); err != nil {
			return err
		}
		var e error
		res, e = m.Status()
		return e
	})
	return res, err
}

// CheckCores queries the upstream channel catalog and persists available.json.
func (m *Manager) CheckCores(ctx context.Context, channel string) (AvailableCatalog, error) {
	if channel == "" {
		channel = m.State.Channel
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return AvailableCatalog{}, fail("管理服务正在停止", http.StatusServiceUnavailable)
	}
	if m.checking {
		m.mu.Unlock()
		return AvailableCatalog{}, fail("正在查询版本，请稍候", http.StatusConflict)
	}
	m.checking = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.checking = false
		m.mu.Unlock()
	}()

	ch, err := ChannelConfig(channel)
	if err != nil {
		return AvailableCatalog{}, err
	}
	res, err := m.Repository.Catalog(ctx, channel)
	nowStr := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	if err != nil {
		m.Available = AvailableCatalog{Channel: channel, Entries: []CoreCatalogEntry{}, CheckedAt: nowStr, Error: err.Error()}
		_ = AtomicJSON(m.AvailableFile, m.Available, 0o600)
		m.Log("warning", "查询 Core 版本失败："+err.Error(), "app")
		return AvailableCatalog{}, err
	}
	m.Available = AvailableCatalog{Channel: channel, Entries: res.Entries, CheckedAt: nowStr, Fallback: res.Fallback}
	_ = AtomicJSON(m.AvailableFile, m.Available, 0o600)
	m.Log("info", fmt.Sprintf("已获取 %s 可用版本：%d 个", ch.Label, len(res.Entries)), "app")
	return m.Available, nil
}

// JobSnapshot returns a copy of the current background core job state.
func (m *Manager) JobSnapshot() JobState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Job
}

// StartJob initiates an asynchronous core install/activate/rollback/remove job.
func (m *Manager) StartJob(action, id string) (map[string]any, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, fail("管理服务正在停止", http.StatusServiceUnavailable)
	}
	if action != "install" && action != "activate" && action != "rollback" && action != "remove" {
		m.mu.Unlock()
		return nil, fail("未知的 Core 操作", http.StatusBadRequest)
	}
	if m.Job.State == "running" {
		m.mu.Unlock()
		return nil, fail("已有 Core 操作进行中，请稍后再试", http.StatusConflict)
	}
	m.mu.Unlock()

	var installEntry *CoreCatalogEntry
	switch action {
	case "install":
		for i := range m.Available.Entries {
			if m.Available.Entries[i].ID == id {
				e := m.Available.Entries[i]
				installEntry = &e
				break
			}
		}
		if installEntry == nil {
			return nil, fail("请先检查当前渠道的可用版本，再选择安装", http.StatusConflict)
		}
		if installEntry.Arch != archName(m.Arch) {
			return nil, fail(fmt.Sprintf("该版本适用于 %s，当前设备为 %s", installEntry.Arch, firstNonEmpty(archName(m.Arch), m.Arch)), http.StatusBadRequest)
		}
		if m.Available.Channel != m.State.Channel {
			return nil, fail("版本渠道已变化，请重新检查更新", http.StatusConflict)
		}
	case "rollback":
		if m.PreviousID == "" {
			return nil, fail("没有可回滚的 Core 版本", http.StatusBadRequest)
		}
	default:
		if _, err := SafeID(id, "Core 版本标识"); err != nil {
			return nil, err
		}
		exists, _ := PathExists(filepath.Join(m.InstalledDir, id))
		if !exists && m.findEntry(id) == nil {
			return nil, fail("Core 版本不存在", http.StatusNotFound)
		}
	}

	msg := "正在准备"
	var total int64
	if action == "install" {
		msg = "正在准备下载"
		total = installEntry.Size
	}
	jobCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.mu.Lock()
	m.Job = JobState{State: "running", Action: action, ID: id, Message: msg, Total: total}
	m.jobCancel = cancel
	m.jobDone = done
	snap := m.Job
	m.mu.Unlock()

	go func() {
		defer close(done)
		runTask := func() error {
			switch action {
			case "install":
				return m.installEntry(jobCtx, *installEntry)
			case "activate":
				return m.activateEntry(id)
			case "rollback":
				return m.activateEntry(m.PreviousID)
			default:
				return m.removeEntry(id)
			}
		}
		var err error
		if action == "install" {
			err = runTask()
		} else {
			m.opMu.Lock()
			err = runTask()
			m.opMu.Unlock()
		}
		m.mu.Lock()
		if err != nil {
			errMsg := err.Error()
			if m.closed {
				errMsg = "操作已中止，当前 Core 保持不变"
			}
			m.Job.State = "error"
			m.Job.Message = errMsg
			m.mu.Unlock()
			m.Log("error", "Core 操作失败："+errMsg, "app")
		} else {
			doneMsg := "Core 操作完成"
			if action == "install" {
				doneMsg = "下载与自检完成，请在版本列表中启用"
			}
			m.Job.State = "success"
			m.Job.Message = doneMsg
			m.mu.Unlock()
			m.Log("info", doneMsg, "app")
		}
		m.mu.Lock()
		m.jobCancel = nil
		m.jobDone = nil
		m.mu.Unlock()
	}()

	return map[string]any{"job": snap}, nil
}

func (m *Manager) setJobProgress(message string, received, total int64) {
	m.mu.Lock()
	if message != "" {
		m.Job.Message = message
	}
	m.Job.Received = received
	if total >= 0 {
		m.Job.Total = total
	}
	m.mu.Unlock()
}

func (m *Manager) installEntry(ctx context.Context, entry CoreCatalogEntry) error {
	target := filepath.Join(m.InstalledDir, entry.ID)
	if ok, _ := PathExists(target); ok {
		return fail("该 Core 版本已经安装", http.StatusBadRequest)
	}
	staging := filepath.Join(m.RuntimeDir, "staging")
	if err := EnsureDir(staging, 0o700); err != nil {
		return err
	}
	session := filepath.Join(staging, fmt.Sprintf("install-%d", time.Now().UnixMilli()))
	if err := EnsureDir(session, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(session)

	archive := filepath.Join(session, "core.gz")
	computedSHA := ""
	if entry.Verified && sha256Hex64Re.MatchString(entry.SHA256) {
		m.setJobProgress("正在下载 Core 并校验 SHA256", 0, entry.Size)
		if err := m.Repository.Download(ctx, entry, archive, func(received, total int64) {
			m.setJobProgress("", received, total)
		}); err != nil {
			return err
		}
		computedSHA = entry.SHA256
	} else {
		m.setJobProgress("正在下载 Core（下载后计算 SHA256）", 0, 0)
		res, err := m.Repository.DownloadUnverified(ctx, entry, archive, func(received, _ int64) {
			m.setJobProgress("", received, 0)
		})
		if err != nil {
			return err
		}
		computedSHA = res.SHA256
	}
	if ctx.Err() != nil {
		return fail("Core 下载已取消", http.StatusBadRequest)
	}
	m.setJobProgress("正在解压并校验架构", 0, -1)
	bin := filepath.Join(session, "mihomo")
	extractOpts := ExtractOptions{Arch: entry.Arch, Mode: 0o555}
	if entry.Verified {
		extractOpts.ExpectedSHA256 = entry.SHA256
		extractOpts.ExpectedSize = entry.Size
	}
	if _, err := ExtractGzip(ctx, archive, bin, extractOpts); err != nil {
		return err
	}
	m.setJobProgress("正在检测 Core 版本", 0, -1)
	output, err := m.Run(ctx, bin, []string{"-v"}, CommandOptions{Timeout: 15 * time.Second})
	if err != nil {
		return err
	}
	ver := ParseCoreVersion(output)
	if ver == "" {
		return fail("下载的 Core 无法识别版本号", http.StatusBadRequest)
	}
	if entry.Version != "" && ver != strings.TrimPrefix(entry.Version, "v") {
		return fail(fmt.Sprintf("下载的 Core 版本 %s 与渠道记录 %s 不一致", ver, entry.Version), http.StatusBadRequest)
	}
	if err := EnsureDir(target, 0o700); err != nil {
		return err
	}
	tmpBin := filepath.Join(target, "mihomo.part")
	if err := copyFile(bin, tmpBin, 0o555); err != nil {
		return err
	}
	if err := os.Rename(tmpBin, filepath.Join(target, "mihomo")); err != nil {
		return err
	}
	binSHA, _ := HashFile(bin)
	size := entry.Size
	if size <= 0 {
		if info, err := os.Stat(archive); err == nil {
			size = info.Size()
		}
	}
	meta := CoreEntry{
		ID:           entry.ID,
		Channel:      entry.Channel,
		ChannelLabel: entry.ChannelLabel,
		Version:      "v" + ver,
		Tag:          entry.Tag,
		Build:        entry.Build,
		Arch:         entry.Arch,
		SHA256:       computedSHA,
		BinarySHA256: binSHA,
		Size:         size,
		Source:       entry.Source,
		Repository:   entry.Repository,
		License:      entry.License,
		PublishedAt:  entry.PublishedAt,
		Verified:     entry.Verified,
		Fallback:     !entry.Verified,
		InstalledAt:  time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
	}
	if err := AtomicJSON(filepath.Join(target, "metadata.json"), meta, 0o600); err != nil {
		return err
	}
	_ = AtomicJSON(filepath.Join(target, "core.json"), map[string]string{"version": ver, "flavor": CoreFlavor(output)}, 0o600)
	m.Log("info", fmt.Sprintf("已安装 Core %s（%s）", meta.Version, entry.Arch), "app")
	return nil
}

func (m *Manager) activateEntry(id string) error {
	target := m.findEntry(id)
	if target == nil {
		return fail("Core 版本不存在", http.StatusNotFound)
	}
	if target.Arch != archName(m.Arch) {
		return fail("Core 架构与设备不匹配", http.StatusBadRequest)
	}
	if id == m.ActiveID {
		return fail("该版本已经在使用", http.StatusConflict)
	}
	ver, _, err := m.validateCore(target)
	if err != nil {
		return err
	}
	wasRunning := m.CoreState == "running" || m.CoreState == "starting"
	if wasRunning {
		m.setJobProgress("正在切换 Core 版本", 0, -1)
	} else {
		m.setJobProgress("正在启用 Core 版本", 0, -1)
	}
	prevActive := m.ActiveID
	prevPrev := m.PreviousID
	if wasRunning {
		m.stopInternal()
	}
	activateErr := func() error {
		if _, err := m.Config.WriteRuntime(m.RuntimeConfigPath, m.runtimeOptions(false), ""); err != nil {
			return err
		}
		if err := m.runConfigTest(target, m.RuntimeConfigPath, ""); err != nil {
			return err
		}
		m.ActiveID = id
		m.PreviousID = prevActive
		if err := m.writeActive(); err != nil {
			return err
		}
		m.refreshUserAgentPrefix()
		if wasRunning {
			if _, err := m.startInternal(AuthInput{}, false); err != nil {
				return err
			}
		}
		return nil
	}()
	if activateErr != nil {
		m.ActiveID = prevActive
		m.PreviousID = prevPrev
		_ = m.writeActive()
		if wasRunning {
			if _, restartErr := m.startInternal(AuthInput{}, false); restartErr != nil {
				m.LastError = restartErr.Error()
				m.Log("error", "恢复原 Core 失败："+restartErr.Error(), "app")
			}
		}
		return fail("切换 Core 失败，已恢复原版本："+activateErr.Error(), http.StatusBadRequest)
	}
	m.Log("info", fmt.Sprintf("已启用 Core %s（%s）", target.Label, ver), "app")
	return nil
}

func (m *Manager) removeEntry(id string) error {
	if id == m.ActiveID {
		return fail("不能删除当前启用的 Core 版本", http.StatusConflict)
	}
	if m.EmbeddedEntry != nil && m.EmbeddedEntry.ID == id {
		return fail("内置 Core 由应用包管理，不能删除", http.StatusConflict)
	}
	entry := m.findEntry(id)
	dir := filepath.Join(m.InstalledDir, id)
	if ok, _ := PathExists(dir); !ok {
		return fail("Core 版本不存在", http.StatusNotFound)
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if m.PreviousID == id {
		m.PreviousID = ""
		_ = m.writeActive()
	}
	label := id
	if entry != nil && entry.Label != "" {
		label = entry.Label
	}
	m.Log("info", "已删除 Core "+label, "app")
	return nil
}

// Proxies aggregates proxy groups, nodes, local proxies, and providers from mihomo.
func (m *Manager) Proxies(ctx context.Context) (map[string]any, error) {
	client, err := m.requireController()
	if err != nil {
		return nil, err
	}
	data, err := client.Proxies(ctx)
	if err != nil {
		return nil, err
	}
	allMap, _ := data["proxies"].(map[string]any)
	proxies := map[string]map[string]any{}
	groups := []map[string]any{}
	groupNames := map[string]bool{}

	for name, rawVal := range allMap {
		val, _ := rawVal.(map[string]any)
		if val == nil {
			continue
		}
		rawHist, _ := val["history"].([]any)
		hist := make([]map[string]any, 0, len(rawHist))
		latestDelay := 0
		startIdx := 0
		if len(rawHist) > 20 {
			startIdx = len(rawHist) - 20
		}
		for _, item := range rawHist[startIdx:] {
			if hm, ok := item.(map[string]any); ok {
				d := jsonInt(hm["delay"])
				hist = append(hist, map[string]any{"time": hm["time"], "delay": d})
				latestDelay = d
			}
		}
		if latestDelay < 0 {
			latestDelay = 0
		}
		alive := true
		if b, ok := val["alive"].(bool); ok {
			alive = b
		}
		typ, _ := val["type"].(string)
		udp, _ := val["udp"].(bool)
		nowSel, _ := val["now"].(string)
		hidden, _ := val["hidden"].(bool)
		proxies[name] = map[string]any{
			"type":    typ,
			"udp":     udp,
			"alive":   alive,
			"delay":   latestDelay,
			"history": hist,
			"now":     nowSel,
			"hidden":  hidden,
		}
		if allList, ok := val["all"].([]any); ok {
			names := make([]string, 0, len(allList))
			for _, a := range allList {
				if s, ok := a.(string); ok {
					names = append(names, s)
				}
			}
			groupNames[name] = true
			groups = append(groups, map[string]any{
				"name":   name,
				"type":   typ,
				"now":    nowSel,
				"all":    names,
				"hidden": hidden,
			})
		}
	}
	sort.Slice(groups, func(i, j int) bool {
		return groups[i]["name"].(string) < groups[j]["name"].(string)
	})

	remoteProviders := map[string]any{}
	if pData, pErr := client.ProxyProviders(ctx); pErr == nil {
		if rp, ok := pData["providers"].(map[string]any); ok {
			remoteProviders = rp
		}
	}
	active, _ := m.Config.ReadActive()
	directNames := DirectProxies(active.Source)
	localProxies := []string{}
	for _, n := range directNames {
		if _, ok := proxies[n]; ok && !groupNames[n] {
			localProxies = append(localProxies, n)
		}
	}

	defs := ProxyProviders(active.Source)
	providers := make([]map[string]any, 0, len(defs))
	for _, def := range defs {
		remote, _ := remoteProviders[def.Name].(map[string]any)
		names := []string{}
		if rawList, ok := remote["proxies"].([]any); ok {
			for _, item := range rawList {
				switch v := item.(type) {
				case string:
					if v != "" && !groupNames[v] {
						names = append(names, v)
						if _, exists := proxies[v]; !exists {
							proxies[v] = map[string]any{"type": "", "udp": false, "alive": true, "delay": 0, "history": []any{}, "now": "", "hidden": false}
						}
					}
				case map[string]any:
					n, _ := v["name"].(string)
					if n != "" && !groupNames[n] {
						names = append(names, n)
						if _, exists := proxies[n]; !exists {
							rawHist, _ := v["history"].([]any)
							latestDelay := 0
							hist := []map[string]any{}
							for _, hi := range rawHist {
								if hm, ok := hi.(map[string]any); ok {
									d := jsonInt(hm["delay"])
									hist = append(hist, map[string]any{"time": hm["time"], "delay": d})
									latestDelay = d
								}
							}
							alive := true
							if b, ok := v["alive"].(bool); ok {
								alive = b
							}
							proxies[n] = map[string]any{
								"type":    v["type"],
								"udp":     v["udp"] == true,
								"alive":   alive,
								"delay":   latestDelay,
								"history": hist,
								"now":     "",
								"hidden":  false,
							}
						}
					}
				}
			}
		}
		pType := def.Type
		if pType == "" && remote != nil {
			if vt, ok := remote["vehicleType"].(string); ok && vt != "" {
				pType = vt
			} else if rt, ok := remote["type"].(string); ok {
				pType = rt
			}
		}
		updatedAt := ""
		var subInfo any
		if remote != nil {
			updatedAt, _ = remote["updatedAt"].(string)
			subInfo = remote["subscriptionInfo"]
		}
		providers = append(providers, map[string]any{
			"name":             def.Name,
			"type":             pType,
			"count":            len(names),
			"proxies":          names,
			"interval":         def.Interval,
			"updatedAt":        updatedAt,
			"subscriptionInfo": subInfo,
			"canRefresh":       true,
		})
	}

	for _, g := range groups {
		gName := g["name"].(string)
		p := proxies[gName]
		if p == nil || p["delay"].(int) > 0 {
			continue
		}
		nowName := g["now"].(string)
		if sel := proxies[nowName]; sel != nil && sel["delay"].(int) > 0 {
			p["delay"] = sel["delay"]
			continue
		}
		minDelay := 0
		for _, member := range g["all"].([]string) {
			if mp := proxies[member]; mp != nil {
				if d := mp["delay"].(int); d > 0 && (minDelay == 0 || d < minDelay) {
					minDelay = d
				}
			}
		}
		if minDelay > 0 {
			p["delay"] = minDelay
		}
	}

	mode := firstNonEmpty(m.RuntimeMode, m.State.Mode, "rule")
	return map[string]any{
		"mode":      mode,
		"groups":    groups,
		"proxies":   proxies,
		"providers": providers,
		"local":     map[string]any{"count": len(localProxies), "proxies": localProxies},
	}, nil
}

// RefreshProvider triggers a proxy-provider reload via mihomo controller.
func (m *Manager) RefreshProvider(ctx context.Context, name string) (map[string]any, error) {
	if name == "" {
		return nil, fail("代理提供商名称无效", http.StatusBadRequest)
	}
	active, err := m.Config.ReadActive()
	if err != nil {
		return nil, err
	}
	found := false
	for _, p := range ProxyProviders(active.Source) {
		if p.Name == name {
			found = true
			break
		}
	}
	if !found {
		return nil, fail("配置中未找到该代理提供商", http.StatusNotFound)
	}
	client, err := m.requireController()
	if err != nil {
		return nil, err
	}
	if err := client.UpdateProxyProvider(ctx, name); err != nil {
		return nil, fail("刷新代理提供商失败："+err.Error(), http.StatusBadRequest)
	}
	m.Log("info", "已刷新代理提供商 "+name, "app")
	return map[string]any{"name": name}, nil
}

// SelectProxy selects a proxy node inside a proxy group.
func (m *Manager) SelectProxy(ctx context.Context, group, name string) (map[string]any, error) {
	client, err := m.requireController()
	if err != nil {
		return nil, err
	}
	if err := client.SelectProxy(ctx, group, name); err != nil {
		return nil, err
	}
	m.Log("info", fmt.Sprintf("已切换代理组 %s 到 %s", group, name), "app")
	return map[string]any{"group": group, "name": name}, nil
}

// Delay tests latency of a single proxy node.
func (m *Manager) Delay(ctx context.Context, name string) (map[string]any, error) {
	client, err := m.requireController()
	if err != nil {
		return nil, err
	}
	res, err := client.Delay(ctx, name, m.State.DelayTestURL, 5000)
	if err != nil {
		return nil, err
	}
	msg, _ := res["message"].(string)
	return map[string]any{"name": name, "delay": jsonInt(res["delay"]), "message": msg}, nil
}

// GroupDelay tests latency of all nodes in a proxy group.
func (m *Manager) GroupDelay(ctx context.Context, group string) (map[string]any, error) {
	client, err := m.requireController()
	if err != nil {
		return nil, err
	}
	res, err := client.GroupDelay(ctx, group, m.State.DelayTestURL, 5000)
	if err != nil {
		return nil, err
	}
	if res == nil {
		res = map[string]any{}
	}
	return map[string]any{"group": group, "delays": res}, nil
}

// DelayAll concurrently tests latency across all non-builtin proxy groups.
func (m *Manager) DelayAll(ctx context.Context) (map[string]any, error) {
	client, err := m.requireController()
	if err != nil {
		return nil, err
	}
	data, err := client.Proxies(ctx)
	if err != nil {
		return nil, err
	}
	allMap, _ := data["proxies"].(map[string]any)
	var groups []string
	for name, rawVal := range allMap {
		if name == "GLOBAL" || name == "COMPATIBLE" {
			continue
		}
		if val, ok := rawVal.(map[string]any); ok {
			if _, hasAll := val["all"].([]any); hasAll {
				groups = append(groups, name)
			}
		}
	}
	limit := m.State.DelayConcurrency
	if limit < 1 {
		limit = 5
	}
	if limit > 20 {
		limit = 20
	}
	results := make(map[string]any, len(groups))
	var resMu sync.Mutex
	jobs := make(chan string, len(groups))
	for _, g := range groups {
		jobs <- g
	}
	close(jobs)

	workers := limit
	if workers > len(groups) {
		workers = len(groups)
	}
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for g := range jobs {
				r, e := client.GroupDelay(ctx, g, m.State.DelayTestURL, 5000)
				resMu.Lock()
				if e != nil {
					results[g] = map[string]string{"error": e.Error()}
				} else {
					results[g] = r
				}
				resMu.Unlock()
			}
		}()
	}
	wg.Wait()

	tested := 0
	for _, val := range results {
		if mp, ok := val.(map[string]any); ok {
			tested += len(mp)
		}
	}
	m.Log("info", fmt.Sprintf("一键测速完成：%d 个策略组，%d 个节点结果", len(groups), tested), "app")
	return map[string]any{"groups": results, "tested": tested, "url": m.State.DelayTestURL, "concurrency": limit}, nil
}

// Connections returns up to 2000 active connections from mihomo.
func (m *Manager) Connections(ctx context.Context) (map[string]any, error) {
	client, err := m.requireController()
	if err != nil {
		return nil, err
	}
	data, err := client.Connections(ctx)
	if err != nil {
		return nil, err
	}
	rawList, _ := data["connections"].([]any)
	upTotal := int64(0)
	downTotal := int64(0)
	if f, ok := data["uploadTotal"].(float64); ok {
		upTotal = int64(f)
	}
	if f, ok := data["downloadTotal"].(float64); ok {
		downTotal = int64(f)
	}
	m.mu.Lock()
	m.ConnectionCount = len(rawList)
	m.SessionTotals = ByteTotals{Up: upTotal, Down: downTotal}
	m.mu.Unlock()

	truncated := len(rawList) > 2000
	limit := len(rawList)
	if limit > 2000 {
		limit = 2000
	}
	items := make([]map[string]any, 0, limit)
	for _, raw := range rawList[:limit] {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		meta, _ := item["metadata"].(map[string]any)
		getMeta := func(k string) string {
			if meta == nil {
				return ""
			}
			s, _ := meta[k].(string)
			return s
		}
		chains := []string{}
		if rawChains, ok := item["chains"].([]any); ok {
			for _, c := range rawChains {
				if cs, ok := c.(string); ok {
					chains = append(chains, cs)
				}
			}
		}
		up, _ := item["upload"].(float64)
		down, _ := item["download"].(float64)
		items = append(items, map[string]any{
			"id":          fmt.Sprint(item["id"]),
			"network":     getMeta("network"),
			"type":        getMeta("type"),
			"host":        getMeta("host"),
			"source":      getMeta("sourceIP"),
			"destination": getMeta("destinationIP"),
			"port":        getMeta("destinationPort"),
			"process":     getMeta("processPath"),
			"chains":      chains,
			"rule":        fmt.Sprint(defaultEmpty(item["rule"])),
			"rulePayload": fmt.Sprint(defaultEmpty(item["rulePayload"])),
			"upload":      int64(up),
			"download":    int64(down),
			"start":       fmt.Sprint(defaultEmpty(item["start"])),
		})
	}
	return map[string]any{
		"connections":   items,
		"uploadTotal":   upTotal,
		"downloadTotal": downTotal,
		"truncated":     truncated,
	}, nil
}

func defaultEmpty(v any) any {
	if v == nil {
		return ""
	}
	return v
}

// CloseConnection closes one active connection by ID.
func (m *Manager) CloseConnection(ctx context.Context, id string) (map[string]any, error) {
	client, err := m.requireController()
	if err != nil {
		return nil, err
	}
	if err := client.CloseConnection(ctx, id); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

// CloseAllConnections closes all active connections.
func (m *Manager) CloseAllConnections(ctx context.Context) (map[string]any, error) {
	client, err := m.requireController()
	if err != nil {
		return nil, err
	}
	if err := client.CloseAllConnections(ctx); err != nil {
		return nil, err
	}
	m.Log("info", "已关闭全部连接", "app")
	return map[string]any{"ok": true}, nil
}

// SetMode switches the active proxy mode (rule/global/direct).
func (m *Manager) SetMode(ctx context.Context, mode string) (map[string]any, error) {
	if mode != "rule" && mode != "global" && mode != "direct" {
		return nil, fail("代理模式无效", http.StatusBadRequest)
	}
	if m.CoreState == "running" {
		client := m.controller()
		if err := client.PatchConfigs(ctx, map[string]any{"mode": mode}); err != nil {
			return nil, fail("切换模式失败："+err.Error(), http.StatusBadRequest)
		}
		if cur, err := client.Configs(ctx); err == nil {
			if curMode, ok := cur["mode"].(string); ok && curMode != mode {
				return nil, fail(fmt.Sprintf("Core 未接受模式切换（当前 %s）", curMode), http.StatusBadRequest)
			}
		}
		m.RuntimeMode = mode
	}
	m.State.Mode = mode
	if err := m.saveState(); err != nil {
		return nil, err
	}
	m.Log("info", "代理模式已切换为 "+mode, "app")
	return map[string]any{"mode": mode}, nil
}
