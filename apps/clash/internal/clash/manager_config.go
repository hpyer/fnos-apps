package clash

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	ipASNRuleRe   = regexp.MustCompile(`(?i)\bIP-ASN\b`)
	curlSummaryRe = regexp.MustCompile(`(\d{3})\s+([\d.]+)\s*$`)
)

func (m *Manager) migrateGeodataFilenames() {
	entries, err := os.ReadDir(m.RuntimeDir)
	if err != nil {
		return
	}
	existing := make(map[string]bool, len(entries))
	for _, e := range entries {
		existing[e.Name()] = true
	}
	for legacy, canonical := range LegacyDatasetFilenames {
		if !existing[legacy] || existing[canonical] {
			continue
		}
		if err := os.Rename(filepath.Join(m.RuntimeDir, legacy), filepath.Join(m.RuntimeDir, canonical)); err == nil {
			delete(existing, legacy)
			existing[canonical] = true
		} else if !os.IsNotExist(err) {
			m.Log("warning", fmt.Sprintf("迁移外部数据文件名 %s -> %s 失败：%s", legacy, canonical, err.Error()), "app")
		}
	}
}

func (m *Manager) ensureGeodata() {
	m.migrateGeodataFilenames()
	geo, _ := m.PackageMeta["geodata"].(map[string]any)
	files, _ := geo["files"].(map[string]any)
	if len(files) == 0 {
		return
	}
	copied := false
	for target := range files {
		canonical := target
		if mapped, ok := LegacyDatasetFilenames[target]; ok {
			canonical = mapped
		}
		src := filepath.Join(m.AppRoot, "cores", "geo", target)
		dst := filepath.Join(m.RuntimeDir, canonical)
		if _, err := os.Stat(src); err != nil {
			continue
		}
		if ok, _ := PathExists(dst); ok {
			continue
		}
		if err := copyFile(src, dst, 0o644); err == nil {
			copied = true
		}
	}
	if copied {
		m.Log("info", "已准备内置 GeoIP / GeoSite 数据", "app")
	}
}

func (m *Manager) requiredDatasetKeys(source string) []string {
	req := []string{"geoip", "geosite", "country"}
	if source != "" && ipASNRuleRe.MatchString(source) {
		req = append(req, "asn")
	}
	if m.State.Channel == "smart" {
		req = append(req, "model")
	}
	return req
}

func (m *Manager) ensureCoreData(source string) {
	if !m.BootstrapData {
		return
	}
	required := m.requiredDatasetKeys(source)
	var missing []DatasetDef
	for _, key := range required {
		def, ok := FindDataset(key)
		if !ok {
			continue
		}
		if exists, _ := PathExists(filepath.Join(m.RuntimeDir, def.Filename)); !exists {
			missing = append(missing, def)
		}
	}
	for i, def := range missing {
		m.Preparation.Step("data", fmt.Sprintf("正在下载 %s（%d/%d），首次运行耗时较长", def.Name, i+1, len(missing)))
		m.Log("info", fmt.Sprintf("首次准备外部数据：%s（%d/%d）", def.Name, i+1, len(missing)), "app")
		if _, err := m.syncDataInternal(context.Background(), def, false, ""); err != nil {
			m.Log("warning", fmt.Sprintf("外部数据 %s 下载失败：%s", def.Name, err.Error()), "app")
			m.Preparation.Detail(fmt.Sprintf("%s 下载失败：%s", def.Name, err.Error()))
		}
	}
}

func (m *Manager) runConfigTest(entry *CoreEntry, configPath, source string) error {
	m.ensureGeodata()
	m.ensureCoreData(source)
	m.Preparation.Step("verify", "正在使用 mihomo -t 校验配置")
	_, err := m.Run(context.Background(), entry.Path, []string{"-t", "-d", m.RuntimeDir, "-f", configPath}, CommandOptions{
		Timeout: configTestTimeout,
		Cwd:     m.RuntimeDir,
		Env:     map[string]string{"HOME": m.RuntimeDir, "SAFE_PATHS": m.RuntimeDir},
	})
	if err != nil {
		var appErr *AppError
		if errors.As(err, &appErr) {
			return err
		}
		redacted := Redact(err.Error(), []string{m.State.ControllerSecret})
		lines := strings.Split(redacted, "\n")
		if len(lines) > 4 {
			lines = lines[len(lines)-4:]
		}
		msg := clampString(strings.Join(lines, " "), 600)
		return fail("配置校验失败："+msg, http.StatusBadRequest)
	}
	return nil
}

// ValidateConfig tests candidate YAML/JSON with `mihomo -t`.
func (m *Manager) ValidateConfig(source, kind string) (map[string]any, error) {
	var res map[string]any
	err := m.withPreparation("校验配置", validateSteps, func() error {
		runtimePath := filepath.Join(m.RuntimeDir, "validate.yaml")
		defer os.Remove(runtimePath)
		candidate := source
		if kind == "subscription" {
			candidate = AugmentSubscriptionConfig(source).Source
		}
		content, err := ComposeRuntimeConfig(candidate, m.runtimeOptions(false))
		if err != nil {
			return err
		}
		if err := AtomicWrite(runtimePath, []byte(content), 0o600); err != nil {
			return err
		}
		entry, err := m.requireActiveEntry()
		if err != nil {
			return err
		}
		if err := m.runConfigTest(entry, runtimePath, candidate); err != nil {
			return err
		}
		res = map[string]any{"ok": true, "info": m.effectiveInfo(ParseConfigInfo(candidate))}
		return nil
	})
	return res, err
}

// SaveConfig validates, backs up, saves, and applies default.yaml.
func (m *Manager) SaveConfig(source string) (map[string]any, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if err := m.assertNoJob(); err != nil {
		return nil, err
	}
	var out map[string]any
	err := m.withPreparation("保存默认配置", applySteps, func() error {
		current, err := m.Config.ReadDefault()
		if err != nil {
			return err
		}
		isDefaultActive := m.Config.Meta.ActiveKind == "default"
		if source == current.Source {
			m.Log("info", "默认配置无变化，未保存", "app")
			st, err := m.Status()
			if err != nil {
				return err
			}
			st["configSaved"] = false
			st["appliedToRuntime"] = false
			out = st
			return nil
		}
		if _, err := m.ValidateConfig(source, "default"); err != nil {
			return err
		}
		wasRunning := m.CoreState == "running" || m.CoreState == "starting"
		m.Preparation.Step("save", "正在保存默认配置并创建备份")
		saved, err := m.Config.SaveDefault(source, "manual")
		if err != nil {
			return err
		}
		if isDefaultActive {
			applyErr := func() error {
				if wasRunning {
					m.stopInternal()
					_, err := m.startInternal(AuthInput{}, false)
					return err
				}
				m.Preparation.Step("launch", "正在写入运行配置并校验")
				if _, err := m.Config.WriteRuntime(m.RuntimeConfigPath, m.runtimeOptions(false), source); err != nil {
					return err
				}
				entry, err := m.requireActiveEntry()
				if err != nil {
					return err
				}
				_, _ = m.applyCoreCapabilities(entry.Path, AuthInput{})
				return m.runConfigTest(entry, m.RuntimeConfigPath, source)
			}()
			if applyErr != nil {
				_ = m.Config.RollbackDefault(saved)
				if wasRunning {
					if _, rErr := m.startInternal(AuthInput{}, false); rErr != nil {
						m.LastError = rErr.Error()
						m.Log("error", "恢复原配置后重启 Core 失败："+rErr.Error(), "app")
					}
				}
				return fail("配置应用失败，已恢复原默认配置："+applyErr.Error(), http.StatusBadRequest)
			}
		}
		if isDefaultActive {
			m.Log("info", "默认配置已保存并应用", "app")
		} else {
			m.Log("info", "默认配置已保存（当前仍使用订阅配置）", "app")
		}
		st, err := m.Status()
		if err != nil {
			return err
		}
		st["configSaved"] = true
		st["appliedToRuntime"] = isDefaultActive
		out = st
		return nil
	})
	return out, err
}

// ReadConfig returns default, active, and redacted runtime config preview.
func (m *Manager) ReadConfig() (map[string]any, error) {
	def, err := m.Config.ReadDefault()
	if err != nil {
		return nil, err
	}
	active, err := m.Config.ReadActive()
	if err != nil {
		return nil, err
	}
	runtimeSource, err := ComposeRuntimeConfig(active.Source, m.runtimeOptions(true))
	if err != nil {
		return nil, err
	}
	runtimeInfo := m.effectiveInfo(active.Info)
	kind := def.Kind
	if active.Kind == "subscription" {
		kind = "subscription"
	}
	return map[string]any{
		"source":         def.Source,
		"info":           runtimeInfo,
		"updatedAt":      active.UpdatedAt,
		"kind":           kind,
		"subscriptionId": active.SubscriptionID,
		"size":           active.Size,
		"managedKeys":    m.managedKeysFor(active.Info),
		"active": map[string]any{
			"kind":           active.Kind,
			"subscriptionId": active.SubscriptionID,
			"name":           active.Name,
			"updatedAt":      active.UpdatedAt,
			"size":           active.Size,
			"augmented":      active.Augmented,
		},
		"defaultConfig": map[string]any{
			"source":    def.Source,
			"info":      def.Info,
			"kind":      def.Kind,
			"updatedAt": def.UpdatedAt,
			"size":      def.Size,
		},
		"runtime": map[string]any{
			"source": Redact(runtimeSource, []string{m.State.ControllerSecret}),
			"info":   runtimeInfo,
			"size":   len(runtimeSource),
		},
	}, nil
}

// RestoreBackup restores a backup into default.yaml and reloads if default is active.
func (m *Manager) RestoreBackup(id string) (map[string]any, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if err := m.assertNoJob(); err != nil {
		return nil, err
	}
	var out map[string]any
	steps := []ProgressStep{
		{Key: "data", Label: "准备外部数据"},
		{Key: "verify", Label: "校验配置"},
		{Key: "launch", Label: "恢复配置"},
	}
	err := m.withPreparation("恢复默认配置备份", steps, func() error {
		restored, err := m.Config.RestoreBackup(id)
		if err != nil {
			return err
		}
		isDefaultActive := m.Config.Meta.ActiveKind == "default"
		if isDefaultActive {
			wasRunning := m.CoreState == "running" || m.CoreState == "starting"
			applyErr := func() error {
				if wasRunning {
					m.stopInternal()
					_, err := m.startInternal(AuthInput{}, false)
					return err
				}
				m.Preparation.Step("launch", "正在校验恢复后的配置")
				if _, err := m.Config.WriteRuntime(m.RuntimeConfigPath, m.runtimeOptions(false), restored.View.Source); err != nil {
					return err
				}
				entry, err := m.requireActiveEntry()
				if err != nil {
					return err
				}
				return m.runConfigTest(entry, m.RuntimeConfigPath, restored.View.Source)
			}()
			if applyErr != nil {
				_ = m.Config.RollbackDefault(restored)
				if wasRunning {
					_, _ = m.startInternal(AuthInput{}, false)
				}
				return fail("恢复备份失败："+applyErr.Error(), http.StatusBadRequest)
			}
		}
		if isDefaultActive {
			m.Log("info", "已从备份恢复默认配置并应用", "app")
		} else {
			m.Log("info", "已从备份恢复默认配置（当前仍使用订阅配置）", "app")
		}
		st, err := m.Status()
		if err != nil {
			return err
		}
		st["appliedToRuntime"] = isDefaultActive
		out = st
		return nil
	})
	return out, err
}

// ActivateDefaultConfig switches the active source back to default.yaml.
func (m *Manager) ActivateDefaultConfig() (map[string]any, error) {
	if m.Config.Meta.ActiveKind == "default" {
		st, err := m.Status()
		if err == nil {
			st["switched"] = false
		}
		return st, err
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if err := m.assertNoJob(); err != nil {
		return nil, err
	}
	var out map[string]any
	err := m.withPreparation("切换到默认配置", applySteps, func() error {
		def, err := m.Config.ReadDefault()
		if err != nil {
			return err
		}
		if _, err := m.ValidateConfig(def.Source, "default"); err != nil {
			return err
		}
		wasRunning := m.CoreState == "running" || m.CoreState == "starting"
		m.Preparation.Step("save", "正在切换当前配置源")
		prevMeta, err := m.Config.SetActive("default", "")
		if err != nil {
			return err
		}
		applyErr := func() error {
			if wasRunning {
				m.stopInternal()
				_, err := m.startInternal(AuthInput{}, false)
				return err
			}
			m.Preparation.Step("launch", "正在写入运行配置并校验")
			if _, err := m.Config.WriteRuntime(m.RuntimeConfigPath, m.runtimeOptions(false), def.Source); err != nil {
				return err
			}
			entry, err := m.requireActiveEntry()
			if err != nil {
				return err
			}
			_, _ = m.applyCoreCapabilities(entry.Path, AuthInput{})
			return m.runConfigTest(entry, m.RuntimeConfigPath, def.Source)
		}()
		if applyErr != nil {
			_ = m.Config.RollbackActive(prevMeta)
			if wasRunning {
				_, _ = m.startInternal(AuthInput{}, false)
			}
			return fail("切换到默认配置失败，已恢复原配置源："+applyErr.Error(), http.StatusBadRequest)
		}
		m.Log("info", "已切换到默认配置", "app")
		st, err := m.Status()
		if err != nil {
			return err
		}
		st["switched"] = true
		out = st
		return nil
	})
	return out, err
}

// UpdateSubscription downloads a subscription and reapplies it if it is currently active.
func (m *Manager) UpdateSubscription(ctx context.Context, id string, fromSchedule bool) (map[string]any, error) {
	item, err := m.Config.FindSubscription(id)
	if err != nil {
		return nil, err
	}
	isActive := m.Config.Meta.ActiveKind == "subscription" && m.Config.Meta.ActiveSubscriptionID == item.ID
	if !isActive {
		m.Log("info", "正在更新订阅 "+item.Name, "app")
		view, err := m.Config.UpdateSubscription(ctx, id)
		if err != nil {
			return nil, err
		}
		m.Log("info", fmt.Sprintf("订阅 %s 已更新", view.Name), "app")
		return subViewMap(view, map[string]any{"reapplied": false}), nil
	}
	if fromSchedule && m.JobSnapshot().State == "running" {
		m.Log("warning", "已有 Core 操作进行中，跳过本次定时更新订阅 "+item.Name, "app")
		return subViewMap(m.Config.SubscriptionViewOf(*item), map[string]any{"reapplied": false, "skipped": true}), nil
	}
	m.Log("info", "正在更新当前订阅 "+item.Name, "app")
	dl, err := m.Config.DownloadSubscription(ctx, id)
	if err != nil {
		return nil, err
	}
	if dl.PreviousText != nil && dl.Downloaded.Text == *dl.PreviousText {
		view, err := m.Config.CommitSubscription(id, dl.Downloaded)
		if err != nil {
			return nil, err
		}
		m.Log("info", fmt.Sprintf("订阅 %s 内容无变化", item.Name), "app")
		return subViewMap(view, map[string]any{"reapplied": false, "unchanged": true}), nil
	}
	prevSnap := *dl.Item

	m.opMu.Lock()
	defer m.opMu.Unlock()
	if err := m.assertNoJob(); err != nil {
		return nil, err
	}
	var out map[string]any
	err = m.withPreparation("更新并应用订阅", applySteps, func() error {
		aug := AugmentSubscriptionConfig(dl.Downloaded.Text)
		if _, err := m.ValidateConfig(aug.Source, "default"); err != nil {
			_ = m.Config.RecordSubscriptionError(id, err.Error())
			m.Log("error", fmt.Sprintf("订阅 %s 更新后校验失败，已保留原配置：%s", item.Name, err.Error()), "app")
			return err
		}
		m.Preparation.Step("save", "正在更新订阅缓存")
		committed, err := m.Config.CommitSubscription(id, dl.Downloaded)
		if err != nil {
			return err
		}
		wasRunning := m.CoreState == "running" || m.CoreState == "starting"
		applyErr := func() error {
			if wasRunning {
				m.stopInternal()
				_, err := m.startInternal(AuthInput{}, false)
				return err
			}
			m.Preparation.Step("launch", "正在写入运行配置并校验")
			if _, err := m.Config.WriteRuntime(m.RuntimeConfigPath, m.runtimeOptions(false), aug.Source); err != nil {
				return err
			}
			entry, err := m.requireActiveEntry()
			if err != nil {
				return err
			}
			_, _ = m.applyCoreCapabilities(entry.Path, AuthInput{})
			return m.runConfigTest(entry, m.RuntimeConfigPath, aug.Source)
		}()
		if applyErr != nil {
			_ = m.Config.RestoreSubscriptionRaw(id, dl.PreviousText, &prevSnap)
			_ = m.Config.RecordSubscriptionError(id, applyErr.Error())
			if wasRunning {
				_, _ = m.startInternal(AuthInput{}, false)
			}
			return fail("订阅更新应用失败，已保留原订阅配置："+applyErr.Error(), http.StatusBadRequest)
		}
		m.Log("info", fmt.Sprintf("订阅 %s 已更新并自动重新应用", item.Name), "app")
		out = subViewMap(committed, map[string]any{"reapplied": true, "augmented": aug.Added})
		return nil
	})
	return out, err
}

func subViewMap(view SubscriptionView, extra map[string]any) map[string]any {
	m := map[string]any{
		"id":                  view.ID,
		"name":                view.Name,
		"urlMasked":           view.URLMasked,
		"intervalHours":       view.IntervalHours,
		"allowPrivateNetwork": view.AllowPrivateNetwork,
		"createdAt":           view.CreatedAt,
		"updatedAt":           view.UpdatedAt,
		"lastError":           view.LastError,
		"size":                view.Size,
		"applied":             view.Applied,
	}
	if view.Info != nil {
		m["info"] = view.Info
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// ApplySubscription activates a downloaded subscription as the active config source.
func (m *Manager) ApplySubscription(id string) (map[string]any, error) {
	item, err := m.Config.FindSubscription(id)
	if err != nil {
		return nil, err
	}
	raw, err := m.Config.ReadSubscriptionContent(id)
	if err != nil {
		return nil, err
	}
	aug := AugmentSubscriptionConfig(raw)
	if len(aug.Added) > 0 {
		m.Log("info", fmt.Sprintf("订阅缺少 %s，已自动补充基础分组与规则", strings.Join(aug.Added, "、")), "app")
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()
	if err := m.assertNoJob(); err != nil {
		return nil, err
	}
	var out map[string]any
	err = m.withPreparation("切换订阅配置", applySteps, func() error {
		if _, err := m.ValidateConfig(aug.Source, "default"); err != nil {
			return err
		}
		wasRunning := m.CoreState == "running" || m.CoreState == "starting"
		m.Preparation.Step("save", "正在切换当前配置源")
		prevMeta, err := m.Config.SetActive("subscription", item.ID)
		if err != nil {
			return err
		}
		applyErr := func() error {
			if wasRunning {
				m.stopInternal()
				_, err := m.startInternal(AuthInput{}, false)
				return err
			}
			m.Preparation.Step("launch", "正在写入运行配置并校验")
			if _, err := m.Config.WriteRuntime(m.RuntimeConfigPath, m.runtimeOptions(false), aug.Source); err != nil {
				return err
			}
			entry, err := m.requireActiveEntry()
			if err != nil {
				return err
			}
			_, _ = m.applyCoreCapabilities(entry.Path, AuthInput{})
			return m.runConfigTest(entry, m.RuntimeConfigPath, aug.Source)
		}()
		if applyErr != nil {
			_ = m.Config.RollbackActive(prevMeta)
			if wasRunning {
				_, _ = m.startInternal(AuthInput{}, false)
			}
			return fail("订阅应用失败，已恢复原配置源："+applyErr.Error(), http.StatusBadRequest)
		}
		m.Log("info", fmt.Sprintf("订阅配置 %s 已应用", item.Name), "app")
		st, err := m.Status()
		if err != nil {
			return err
		}
		st["augmented"] = aug.Added
		out = st
		return nil
	})
	return out, err
}

// SaveSubscriptionContent saves manual edits to a subscription file and reloads if active.
func (m *Manager) SaveSubscriptionContent(id, source string) (map[string]any, error) {
	item, err := m.Config.FindSubscription(id)
	if err != nil {
		return nil, err
	}
	current, _ := m.Config.ReadSubscriptionContent(id)
	if source == current {
		st, err := m.Status()
		if err == nil {
			st["configSaved"] = false
			st["appliedToRuntime"] = false
		}
		return st, err
	}
	isActive := m.Config.Meta.ActiveKind == "subscription" && m.Config.Meta.ActiveSubscriptionID == item.ID
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if err := m.assertNoJob(); err != nil {
		return nil, err
	}
	var out map[string]any
	err = m.withPreparation("保存订阅配置", applySteps, func() error {
		aug := AugmentSubscriptionConfig(source)
		if _, err := m.ValidateConfig(aug.Source, "default"); err != nil {
			return err
		}
		m.Preparation.Step("save", "正在保存订阅配置")
		saved, err := m.Config.SaveSubscriptionContent(item.ID, source)
		if err != nil {
			return err
		}
		if isActive {
			wasRunning := m.CoreState == "running" || m.CoreState == "starting"
			applyErr := func() error {
				if wasRunning {
					m.stopInternal()
					_, err := m.startInternal(AuthInput{}, false)
					return err
				}
				m.Preparation.Step("launch", "正在写入运行配置并校验")
				if _, err := m.Config.WriteRuntime(m.RuntimeConfigPath, m.runtimeOptions(false), aug.Source); err != nil {
					return err
				}
				entry, err := m.requireActiveEntry()
				if err != nil {
					return err
				}
				_, _ = m.applyCoreCapabilities(entry.Path, AuthInput{})
				return m.runConfigTest(entry, m.RuntimeConfigPath, aug.Source)
			}()
			if applyErr != nil {
				_ = m.Config.RestoreSubscriptionRaw(item.ID, saved.PreviousText, &saved.PreviousSnapshot)
				if wasRunning {
					_, _ = m.startInternal(AuthInput{}, false)
				}
				return fail("保存订阅配置失败，已恢复原订阅内容："+applyErr.Error(), http.StatusBadRequest)
			}
		}
		if isActive {
			m.Log("info", fmt.Sprintf("订阅 %s 已保存并应用", item.Name), "app")
		} else {
			m.Log("info", fmt.Sprintf("订阅 %s 已保存本地修改", item.Name), "app")
		}
		st, err := m.Status()
		if err != nil {
			return err
		}
		st["configSaved"] = true
		st["appliedToRuntime"] = isActive
		st["augmented"] = aug.Added
		out = st
		return nil
	})
	return out, err
}

// DataReadiness reports missing required datasets for first start.
func (m *Manager) DataReadiness() map[string]any {
	m.migrateGeodataFilenames()
	required := m.requiredDatasetKeys("")
	missing := []string{}
	names := []string{}
	for _, key := range required {
		def, ok := FindDataset(key)
		if !ok {
			continue
		}
		if exists, _ := PathExists(filepath.Join(m.RuntimeDir, def.Filename)); !exists {
			missing = append(missing, key)
			names = append(names, def.Name)
		}
	}
	return map[string]any{
		"ready":   len(missing) == 0,
		"missing": missing,
		"channel": m.State.Channel,
		"names":   names,
	}
}

func (m *Manager) dataSettingsView() map[string]any {
	opts := make([]map[string]string, 0, len(ModelOrder))
	for _, id := range ModelOrder {
		opts = append(opts, map[string]string{"id": id, "label": ModelLabels[id], "url": ModelURLs[id]})
	}
	urls := make(map[string]string, len(m.State.DataURLs))
	for k, v := range m.State.DataURLs {
		urls[k] = v
	}
	return map[string]any{
		"autoUpdate":    m.State.DataAutoUpdate,
		"intervalHours": m.State.DataIntervalHours,
		"model":         m.State.DataModel,
		"modelOptions":  opts,
		"urls":          urls,
	}
}

// DataStatus returns external dataset settings and file statuses.
func (m *Manager) DataStatus() map[string]any {
	m.ensureGeodata()
	items := make([]map[string]any, 0, len(Datasets))
	for _, def := range Datasets {
		file := filepath.Join(m.RuntimeDir, def.Filename)
		var size int64
		updatedAt := ""
		if info, err := os.Stat(file); err == nil {
			size = info.Size()
			updatedAt = info.ModTime().UTC().Format("2006-01-02T15:04:05.000Z")
		}
		u := m.State.DataURLs[def.Key]
		if u == "" {
			u = def.URL
		}
		items = append(items, map[string]any{
			"key":         def.Key,
			"name":        def.Name,
			"filename":    def.Filename,
			"description": def.Description,
			"model":       def.Model,
			"url":         u,
			"size":        size,
			"updatedAt":   updatedAt,
			"exists":      size > 0,
		})
	}
	return map[string]any{"settings": m.dataSettingsView(), "items": items}
}

// SaveDataSettings updates external dataset auto-update, Smart model, and URLs.
func (m *Manager) SaveDataSettings(input struct {
	AutoUpdate    *bool             `json:"autoUpdate"`
	IntervalHours *int              `json:"intervalHours"`
	Model         *string           `json:"model"`
	URLs          map[string]string `json:"urls"`
}) (map[string]any, error) {
	if input.AutoUpdate != nil {
		m.State.DataAutoUpdate = *input.AutoUpdate
	}
	if input.IntervalHours != nil {
		h := *input.IntervalHours
		if h < 1 || h > 720 {
			return nil, fail("数据更新间隔必须是 1–720 小时", http.StatusBadRequest)
		}
		m.State.DataIntervalHours = h
	}
	if input.Model != nil {
		if _, ok := ModelURLs[*input.Model]; !ok {
			return nil, fail("Smart 模型版本无效", http.StatusBadRequest)
		}
		m.State.DataModel = *input.Model
		if _, hasModelURL := input.URLs["model"]; !hasModelURL {
			m.State.DataURLs["model"] = ModelURLs[*input.Model]
		}
	}
	for _, def := range Datasets {
		raw, ok := input.URLs[def.Key]
		if !ok {
			continue
		}
		parsed, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || parsed.Host == "" {
			return nil, fail("数据地址无效："+def.Key, http.StatusBadRequest)
		}
		if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil {
			return nil, fail("数据地址必须是 HTTP/HTTPS："+def.Key, http.StatusBadRequest)
		}
		m.State.DataURLs[def.Key] = parsed.String()
	}
	if err := m.saveState(); err != nil {
		return nil, err
	}
	return m.DataStatus(), nil
}

// SyncData downloads one external dataset and optionally restarts the running core.
func (m *Manager) SyncData(ctx context.Context, key string, restart bool, overrideURL string) (map[string]any, error) {
	def, ok := FindDataset(key)
	if !ok {
		return nil, fail("未知的数据类型", http.StatusBadRequest)
	}
	var out map[string]any
	steps := []ProgressStep{
		{Key: "download", Label: "下载" + def.Name},
		{Key: "restart", Label: "重启内核以加载数据"},
	}
	err := m.withPreparation("同步"+def.Name, steps, func() error {
		var e error
		out, e = m.syncDataInternal(ctx, def, restart, overrideURL)
		return e
	})
	return out, err
}

func (m *Manager) syncDataInternal(ctx context.Context, def DatasetDef, restart bool, overrideURL string) (map[string]any, error) {
	if overrideURL != "" {
		parsed, err := url.Parse(strings.TrimSpace(overrideURL))
		if err != nil || parsed.Host == "" {
			return nil, fail("数据更新地址无效", http.StatusBadRequest)
		}
		if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil {
			return nil, fail("数据更新地址必须是 HTTP/HTTPS", http.StatusBadRequest)
		}
		m.State.DataURLs[def.Key] = parsed.String()
		_ = m.saveState()
	}
	rawURL := m.State.DataURLs[def.Key]
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fail("数据更新地址必须是 HTTP/HTTPS", http.StatusBadRequest)
	}
	if m.Preparation.Has("download") {
		m.Preparation.Step("download", "正在下载"+def.Name)
	}
	candidates := DatasetDownloadCandidates(parsed.String())
	var payload []byte
	var lastErr error
	for idx, candidate := range candidates {
		m.Preparation.Bytes(0, 0)
		timeout := 120 * time.Second
		if len(candidates) > 1 {
			timeout = 45 * time.Second
		}
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		data, err := m.downloadDatasetCandidate(reqCtx, candidate)
		cancel()
		if err == nil {
			payload = data
			break
		}
		lastErr = err
		if idx+1 < len(candidates) {
			m.Log("warning", fmt.Sprintf("外部数据 %s 主源下载失败（%s），尝试备用源", def.Name, err.Error()), "app")
		}
	}
	if payload == nil {
		return nil, lastErr
	}
	if err := EnsureDir(m.RuntimeDir, 0o700); err != nil {
		return nil, err
	}
	dst := filepath.Join(m.RuntimeDir, def.Filename)
	if err := AtomicWrite(dst, payload, 0o644); err != nil {
		return nil, err
	}
	nowStr := time.UnixMilli(m.Now()).UTC().Format("2006-01-02T15:04:05.000Z")
	m.State.DataUpdatedAt[def.Key] = nowStr
	_ = m.saveState()
	m.Log("info", fmt.Sprintf("已更新外部数据 %s（%d 字节）", def.Name, len(payload)), "app")
	if restart && m.CoreState == "running" {
		m.Preparation.Step("restart", "正在重启内核以加载新数据")
		m.opMu.Lock()
		m.stopInternal()
		_, rErr := m.startInternal(AuthInput{}, false)
		m.opMu.Unlock()
		if rErr != nil {
			m.Log("warning", "外部数据已更新，但 Core 重启失败："+rErr.Error(), "app")
		} else {
			m.Log("info", "外部数据已应用，Core 已重启", "app")
		}
	}
	return map[string]any{"key": def.Key, "filename": def.Filename, "size": len(payload), "updatedAt": nowStr}, nil
}

func (m *Manager) downloadDatasetCandidate(ctx context.Context, rawURL string) ([]byte, error) {
	current := rawURL
	for hop := 0; hop < 6; hop++ {
		resp, err := m.GitHubFetch(ctx, current, map[string]string{"user-agent": "fnos-clash-manager"})
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == 301 || resp.StatusCode == 302 || resp.StatusCode == 303 || resp.StatusCode == 307 || resp.StatusCode == 308 {
			loc := resp.Header.Get("Location")
			resp.Body.Close()
			if loc == "" {
				return nil, fail("数据下载重定向缺少目标地址", http.StatusBadGateway)
			}
			baseU, _ := url.Parse(current)
			nextU, err := baseU.Parse(loc)
			if err != nil {
				return nil, fail("数据下载重定向地址无效", http.StatusBadGateway)
			}
			current = nextU.String()
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fail(fmt.Sprintf("数据下载失败：HTTP %d", resp.StatusCode), http.StatusBadGateway)
		}
		if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
			return nil, fail("数据下载返回 HTML 页面而非数据文件", http.StatusBadGateway)
		}
		expected := resp.ContentLength
		if expected < 0 {
			expected = 0
		}
		m.Preparation.Bytes(0, expected)
		var buf bytes.Buffer
		tmp := make([]byte, 32*1024)
		for {
			n, readErr := resp.Body.Read(tmp)
			if n > 0 {
				if int64(buf.Len()+n) > 128*1024*1024 {
					return nil, fail("数据文件超过 128 MiB 限制", http.StatusBadRequest)
				}
				buf.Write(tmp[:n])
				m.Preparation.Bytes(int64(buf.Len()), expected)
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				return nil, readErr
			}
		}
		if buf.Len() == 0 {
			return nil, fail("数据文件为空", http.StatusBadRequest)
		}
		return buf.Bytes(), nil
	}
	return nil, fail("数据下载重定向次数过多", http.StatusBadGateway)
}

// SyncAllData downloads all managed datasets and restarts the running core once.
func (m *Manager) SyncAllData(ctx context.Context, restart bool) ([]map[string]any, error) {
	steps := make([]ProgressStep, 0, len(Datasets)+1)
	for _, d := range Datasets {
		steps = append(steps, ProgressStep{Key: d.Key, Label: d.Name})
	}
	steps = append(steps, ProgressStep{Key: "restart", Label: "重启内核以加载数据"})
	var results []map[string]any
	err := m.withPreparation("同步外部数据", steps, func() error {
		for _, def := range Datasets {
			m.Preparation.Step(def.Key, "正在下载"+def.Name)
			r, err := m.syncDataInternal(ctx, def, false, "")
			if err != nil {
				return err
			}
			results = append(results, r)
		}
		if restart && m.CoreState == "running" {
			m.Preparation.Step("restart", "正在重启内核以加载新数据")
			m.opMu.Lock()
			m.stopInternal()
			_, rErr := m.startInternal(AuthInput{}, false)
			m.opMu.Unlock()
			if rErr != nil {
				m.Log("warning", "外部数据已更新，但 Core 重启失败："+rErr.Error(), "app")
			} else {
				m.Log("info", "外部数据已全部应用，Core 已重启", "app")
			}
		}
		return nil
	})
	return results, err
}

// TestURL tests outbound connectivity through the NAS system proxy (if enabled) using curl.
func (m *Manager) TestURL(ctx context.Context, rawInput string) (map[string]any, error) {
	raw := strings.TrimSpace(rawInput)
	if raw == "" {
		return nil, fail("请输入测试网址", http.StatusBadRequest)
	}
	if len(raw) > 2048 {
		return nil, fail("测试网址过长", http.StatusBadRequest)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fail("测试网址格式无效", http.StatusBadRequest)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fail("只支持 HTTP/HTTPS 网址", http.StatusBadRequest)
	}
	if u.User != nil {
		return nil, fail("测试网址不能包含用户名或密码", http.StatusBadRequest)
	}
	proxy := m.systemProxyState()
	tun := m.tunStatus()
	if tun.Active && !(proxy.Enabled && proxy.Port > 0) {
		return map[string]any{
			"url":     u.String(),
			"proxy":   map[string]any{"enabled": false},
			"skipped": true,
			"reason":  "增强模式已开启，应用进程 UID 被 TUN 排除；应用自身直连不代表系统流量，请用终端 curl 验证 TUN。",
		}, nil
	}
	args := []string{"-sS", "-L", "--max-redirs", "5", "-o", "/dev/null", "-w", "%{http_code} %{time_total}", "--max-time", "15"}
	proxyObj := map[string]any{"enabled": false}
	if proxy.Enabled && proxy.Port > 0 {
		args = append(args, "-x", fmt.Sprintf("http://127.0.0.1:%d", proxy.Port), "--noproxy", "")
		proxyObj = map[string]any{"enabled": true, "port": proxy.Port}
	} else {
		args = append(args, "--noproxy", "*")
	}
	args = append(args, u.String())
	out, err := m.Run(ctx, "curl", args, CommandOptions{Timeout: 20 * time.Second})
	if err != nil {
		redacted := Redact(err.Error(), []string{m.State.ControllerSecret})
		if len(redacted) > 400 {
			redacted = redacted[len(redacted)-400:]
		}
		return map[string]any{"url": u.String(), "proxy": proxyObj, "ok": false, "error": redacted}, nil
	}
	code := "000"
	seconds := ""
	if match := curlSummaryRe.FindStringSubmatch(strings.TrimSpace(out)); match != nil {
		code = match[1]
		seconds = match[2]
	}
	return map[string]any{"url": u.String(), "proxy": proxyObj, "ok": true, "code": code, "seconds": seconds}, nil
}

// Diagnostics returns comprehensive network, TUN, system proxy, and privilege diagnostics.
func (m *Manager) Diagnostics() (map[string]any, error) {
	active, err := m.Config.ReadActive()
	if err != nil {
		return nil, err
	}
	info := m.effectiveInfo(active.Info)
	source := active.Source

	addresses := []map[string]string{}
	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			addrs, _ := iface.Addrs()
			for _, a := range addrs {
				if ipNet, ok := a.(*net.IPNet); ok {
					if v4 := ipNet.IP.To4(); v4 != nil && !v4.IsLoopback() {
						addresses = append(addresses, map[string]string{"iface": iface.Name, "address": v4.String()})
					}
				}
			}
		}
	}
	tunState := m.tunStatus()
	activeEntry := m.findEntry(m.ActiveID)
	activePath := ""
	mountOpts := ""
	if activeEntry != nil {
		activePath = activeEntry.Path
		mountOpts = m.mountOptions(activeEntry.Path)
	}
	dnsServers := m.systemDNSServers()
	proxyState := m.systemProxyState()
	proxyWritable := m.systemProxyWritable()
	helperReady := m.serviceHelperReady()

	checks := []map[string]any{}
	var lanReachable *bool
	if m.CoreState == "running" {
		addrLimit := len(addresses)
		if addrLimit > 3 {
			addrLimit = 3
		}
		type portPair struct {
			name string
			port int
		}
		var portList []portPair
		for k, p := range info.Ports {
			if p > 0 {
				portList = append(portList, portPair{k, p})
			}
		}
		if len(portList) > 2 {
			portList = portList[:2]
		}
		for _, a := range addresses[:addrLimit] {
			for _, pp := range portList {
				ok := canConnectTCP(a["address"], pp.port, 1500*time.Millisecond)
				checks = append(checks, map[string]any{"iface": a["iface"], "address": a["address"], "name": pp.name, "port": pp.port, "reachable": ok})
				if ok {
					t := true
					lanReachable = &t
				}
			}
		}
		if lanReachable == nil && len(checks) > 0 {
			f := false
			lanReachable = &f
		}
	}

	hints := []string{}
	if m.CoreState != "running" {
		hints = append(hints, "Core 未运行，请先启动 Core 后再诊断局域网访问。")
	}
	if info.AllowLan == nil || !*info.AllowLan {
		hints = append(hints, "配置未开启 allow-lan，其他设备无法通过本机代理端口上网。请在配置中加入 allow-lan: true 并保存应用。")
	}
	hasAuth := containsString(info.Keys, "authentication")
	if hasAuth {
		hints = append(hints, "配置启用了代理认证（authentication），局域网客户端需要填写对应的用户名和密码。")
	}
	bindAddr := TopLevelValue(source, "bind-address")
	if containsString(info.Keys, "bind-address") && bindAddr != "*" {
		hints = append(hints, fmt.Sprintf("bind-address 当前为 %s，只绑定特定地址时其他网卡将无法访问。", bindAddr))
	}
	if lanReachable != nil && !*lanReachable {
		hints = append(hints, "Core 正在运行，但从本机局域网地址无法连接代理端口：请检查 bind-address、fnOS 防火墙或端口是否被占用。")
	}
	if lanReachable != nil && *lanReachable {
		hints = append(hints, "代理端口在局域网地址上可以连接。若其他设备仍无法上网，请检查虚拟机网络模式（NAT 需端口转发，建议桥接）、宿主机防火墙，以及宿主机代理工具的 TUN / fake-ip 是否会拦截虚拟机流量。")
	}
	if len(addresses) == 0 {
		hints = append(hints, "未发现局域网 IPv4 地址，请检查虚拟机网卡配置。")
	}
	if tunState.Configured && !tunState.Active {
		hints = append(hints, "增强模式未生效："+tunState.Message)
	}
	if tunState.Configured && tunState.Active {
		hints = append(hints, fmt.Sprintf("增强模式已生效：TUN 网卡 %s 已创建；请用不带代理的 curl 验证实际流量。", tunState.Device))
	}
	if strings.Contains(mountOpts, "nosuid") {
		hints = append(hints, "Core 所在文件系统为 nosuid，file capabilities 会被内核忽略，TUN 无法获得 CAP_NET_ADMIN；需要把 Core 放到非 nosuid 路径或改由 root 运行。")
	}
	if tunState.Capability.Known && tunState.Capability.CapNetAdmin != nil && !*tunState.Capability.CapNetAdmin {
		hints = append(hints, "Core 当前没有 CAP_NET_ADMIN；请重新安装/升级应用，或按 README 初始化服务模式 helper，然后重启内核。")
	}
	if !proxyWritable && !helperReady {
		hints = append(hints, "系统代理需要 root-owned 服务模式 helper；请重新安装/升级应用，或按 README 执行一次性 root 初始化，然后重试。")
	}
	if proxyState.Enabled {
		hints = append(hints, "NAS 系统代理只写入 /etc/environment，仅对之后新登录的会话生效；当前 SSH shell、已运行服务不会自动使用它。透明代理请使用增强模式（TUN）。")
	}

	uptime := int64(0)
	if m.StartedAt > 0 {
		uptime = clampPos(time.Now().UnixMilli() - m.StartedAt)
	}
	return map[string]any{
		"app":       map[string]any{"version": m.Version},
		"userAgent": m.UserAgent(),
		"platform":  map[string]any{"os": m.Platform, "arch": m.Arch, "supported": m.PlatformSupported()},
		"core": map[string]any{
			"state":        m.CoreState,
			"running":      m.CoreState == "running",
			"version":      m.CoreVersion,
			"uptimeMs":     uptime,
			"activeId":     m.ActiveID,
			"path":         activePath,
			"mountOptions": mountOpts,
		},
		"dns": map[string]any{"servers": dnsServers},
		"config": map[string]any{
			"allowLan":       info.AllowLan,
			"bindAddress":    bindAddr,
			"ports":          info.Ports,
			"mode":           info.Mode,
			"logLevel":       info.LogLevel,
			"authentication": hasAuth,
			"dns":            containsString(info.Keys, "dns"),
		},
		"tun": map[string]any{
			"configured":      tunState.Configured,
			"active":          tunState.Active,
			"device":          tunState.Device,
			"devicePresent":   tunState.TunDevicePresent,
			"capNetAdmin":     tunState.Capability.CapNetAdmin,
			"capabilityKnown": tunState.Capability.Known,
			"capabilityError": m.CapabilityError,
			"message":         tunState.Message,
		},
		"systemProxy": map[string]any{"enabled": proxyState.Enabled, "port": proxyState.Port, "writable": proxyWritable},
		"serviceMode": map[string]any{"ready": helperReady, "helperDir": m.PrivilegedHelperDir},
		"network":     map[string]any{"addresses": addresses, "checks": checks, "lanReachable": lanReachable},
		"hints":       hints,
	}, nil
}

func canConnectTCP(host string, port int, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func containsString(list []string, target string) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}
