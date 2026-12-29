package clash

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const maxRuntimeRules = 20000

var rulesApplySteps = []ProgressStep{
	{Key: "verify", Label: "校验规则"},
	{Key: "save", Label: "保存规则"},
	{Key: "launch", Label: "应用规则"},
}

func (m *Manager) loadCustomRules() {
	store := DefaultCustomRuleStore()
	ok, err := ReadJSON(m.CustomRulesFile, &store)
	if err != nil {
		m.Log("warning", "读取自定义规则失败，已按空列表处理："+err.Error(), "app")
		m.CustomRules = DefaultCustomRuleStore()
		return
	}
	if !ok {
		m.CustomRules = DefaultCustomRuleStore()
		return
	}
	if store.Version <= 0 {
		store.Version = 1
	}
	if store.Revision == "" {
		store.Revision = RandomSecret(8)
	}
	if store.Rules == nil {
		store.Rules = []CustomRule{}
	}
	normalized, err := NormalizeAndValidateCustomRules(store.Rules)
	if err != nil {
		m.Log("warning", "自定义规则文件包含无效条目，已按空列表处理："+err.Error(), "app")
		m.CustomRules = DefaultCustomRuleStore()
		return
	}
	store.Rules = normalized
	m.CustomRules = store
}

func (m *Manager) saveCustomRulesFile(store CustomRuleStore) error {
	return AtomicJSON(m.CustomRulesFile, store, 0o600)
}

func (m *Manager) customRulesSnapshot() CustomRuleStore {
	m.mu.Lock()
	defer m.mu.Unlock()
	rules := make([]CustomRule, len(m.CustomRules.Rules))
	copy(rules, m.CustomRules.Rules)
	return CustomRuleStore{
		Version:  m.CustomRules.Version,
		Revision: m.CustomRules.Revision,
		Rules:    rules,
	}
}

// RulesView returns custom rules with per-rule effective status, available policies (including hidden groups),
// rule providers, and supported rule types for the active config source.
func (m *Manager) RulesView() (map[string]any, error) {
	active, err := m.Config.ReadActive()
	if err != nil {
		return nil, err
	}
	store := m.customRulesSnapshot()
	effectiveLines, issues := EffectiveCustomRules(active.Source, store.Rules)
	groups := ParseProxyGroups(active.Source)
	ruleProviders := ParseRuleProviderNames(active.Source)

	items := make([]map[string]any, 0, len(store.Rules))
	for _, r := range store.Rules {
		issue := issues[r.ID]
		effective := r.Enabled && issue == ""
		items = append(items, map[string]any{
			"id":        r.ID,
			"type":      r.Type,
			"payload":   r.Payload,
			"policy":    r.Policy,
			"noResolve": r.NoResolve,
			"enabled":   r.Enabled,
			"effective": effective,
			"issue":     issue,
		})
	}

	mode := m.RuntimeMode
	if mode == "" {
		mode = m.State.Mode
	}
	if mode == "" {
		mode = "rule"
	}

	return map[string]any{
		"revision":      store.Revision,
		"rules":         items,
		"injected":      len(effectiveLines),
		"mode":          mode,
		"ruleProviders": ruleProviders,
		"types":         SupportedRuleTypes(),
		"policies": map[string]any{
			"builtin": BuiltinPolicies(),
			"groups":  groups,
		},
	}, nil
}

// RuntimeRules fetches the currently loaded rules from mihomo Controller `/rules`.
func (m *Manager) RuntimeRules(ctx context.Context) (map[string]any, error) {
	client, err := m.requireController()
	if err != nil {
		return nil, err
	}
	data, err := client.Rules(ctx)
	if err != nil {
		return nil, err
	}

	rpData, _ := client.RuleProviders(ctx)

	active, _ := m.Config.ReadActive()
	store := m.customRulesSnapshot()
	effectiveLines, _ := EffectiveCustomRules(active.Source, store.Rules)
	return buildRuntimeRulesResponse(data, rpData, len(effectiveLines)), nil
}

func buildRuntimeRulesResponse(data, rpData map[string]any, customCount int) map[string]any {
	providerCounts := map[string]int{}
	if rpData != nil {
		if providers, ok := rpData["providers"].(map[string]any); ok {
			for name, rawProv := range providers {
				prov, _ := rawProv.(map[string]any)
				if prov == nil {
					continue
				}
				if rc, ok := prov["ruleCount"].(float64); ok && rc >= 0 {
					providerCounts[name] = int(rc)
				}
			}
		}
	}

	rawList, _ := data["rules"].([]any)
	total := len(rawList)
	truncated := total > maxRuntimeRules
	limit := total
	if limit > maxRuntimeRules {
		limit = maxRuntimeRules
	}

	items := make([]map[string]any, 0, limit)
	for i, raw := range rawList[:limit] {
		row, _ := raw.(map[string]any)
		if row == nil {
			continue
		}
		idx := i
		if f, ok := row["index"].(float64); ok {
			idx = int(f)
		}
		ruleType := fmt.Sprint(defaultEmpty(row["type"]))
		payload := fmt.Sprint(defaultEmpty(row["payload"]))
		size := -1
		if f, ok := row["size"].(float64); ok {
			size = int(f)
		}
		if size < 0 && (strings.EqualFold(ruleType, "RuleSet") || strings.EqualFold(ruleType, "RULE-SET")) {
			if rc, ok := providerCounts[payload]; ok {
				size = rc
			} else if base, _, found := strings.Cut(payload, ","); found {
				if rc, ok := providerCounts[strings.TrimSpace(base)]; ok {
					size = rc
				}
			}
		}
		var hitCount any = nil
		hitAt := ""
		if extra, ok := row["extra"].(map[string]any); ok && extra != nil {
			if hc, ok := extra["hitCount"].(float64); ok {
				hitCount = int64(hc)
			}
			if ha, ok := extra["hitAt"].(string); ok {
				hitAt = ha
			}
		}
		items = append(items, map[string]any{
			"index":    idx,
			"type":     ruleType,
			"payload":  payload,
			"proxy":    fmt.Sprint(defaultEmpty(row["proxy"])),
			"size":     size,
			"hitCount": hitCount,
			"hitAt":    hitAt,
			"custom":   i < customCount,
		})
	}

	return map[string]any{
		"rules":       items,
		"total":       total,
		"customCount": customCount,
		"truncated":   truncated,
	}
}

// SaveCustomRules validates, persists, and hot-reloads custom rules with automatic rollback on failure.
func (m *Manager) SaveCustomRules(ctx context.Context, revision string, input []CustomRule) (map[string]any, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if err := m.assertNoJob(); err != nil {
		return nil, err
	}

	var out map[string]any
	err := m.withPreparation("应用自定义规则", rulesApplySteps, func() error {
		prevStore := m.customRulesSnapshot()
		if revision != "" && prevStore.Revision != "" && revision != prevStore.Revision {
			return fail("规则已在其他页面修改，请刷新后重试", http.StatusConflict)
		}

		normalized, err := NormalizeAndValidateCustomRules(input)
		if err != nil {
			return err
		}

		active, err := m.Config.ReadActive()
		if err != nil {
			return err
		}

		nextStore := CustomRuleStore{
			Version:  1,
			Revision: RandomSecret(8),
			Rules:    normalized,
		}

		// Compose candidate runtime config and validate with `mihomo -t` before persisting.
		opts := m.runtimeOptions(false)
		opts.CustomRules = normalized
		candidateContent, err := ComposeRuntimeConfig(active.Source, opts)
		if err != nil {
			return err
		}

		if m.PlatformSupported() {
			validatePath := filepath.Join(m.RuntimeDir, "validate-rules.yaml")
			defer os.Remove(validatePath)
			if err := AtomicWrite(validatePath, []byte(candidateContent), 0o600); err != nil {
				return err
			}
			entry, err := m.requireActiveEntry()
			if err != nil {
				return err
			}
			if err := m.runConfigTest(entry, validatePath, candidateContent); err != nil {
				return err
			}
		}

		m.Preparation.Step("save", "正在保存自定义规则")
		if err := m.saveCustomRulesFile(nextStore); err != nil {
			return err
		}
		m.mu.Lock()
		m.CustomRules = nextStore
		m.mu.Unlock()

		wasRunning := m.CoreState == "running" || m.CoreState == "starting"
		applyErr := func() error {
			m.Preparation.Step("launch", "正在更新运行配置")
			if err := AtomicWrite(m.RuntimeConfigPath, []byte(candidateContent), 0o600); err != nil {
				return err
			}
			if !m.PlatformSupported() || !wasRunning {
				return nil
			}
			m.Preparation.Step("launch", "正在热重载运行规则")
			client := m.controller()
			if err := client.ReloadConfig(ctx, m.RuntimeConfigPath); err != nil {
				m.Log("warning", "规则热重载失败，回退为重启内核："+err.Error(), "app")
				m.Preparation.Step("launch", "热重载失败，正在重启内核应用规则")
				m.stopInternal()
				_, startErr := m.startInternal(AuthInput{}, false)
				return startErr
			}
			return nil
		}()

		if applyErr != nil {
			// Roll back store, runtime config, and core state.
			m.mu.Lock()
			m.CustomRules = prevStore
			m.mu.Unlock()
			_ = m.saveCustomRulesFile(prevStore)
			prevOpts := m.runtimeOptions(false)
			if prevContent, cErr := ComposeRuntimeConfig(active.Source, prevOpts); cErr == nil {
				_ = AtomicWrite(m.RuntimeConfigPath, []byte(prevContent), 0o600)
				if m.PlatformSupported() && wasRunning {
					if m.CoreState == "running" {
						_ = m.controller().ReloadConfig(context.Background(), m.RuntimeConfigPath)
					} else {
						if _, rErr := m.startInternal(AuthInput{}, false); rErr != nil {
							m.LastError = rErr.Error()
							m.Log("error", "恢复原规则后重启 Core 失败："+rErr.Error(), "app")
						}
					}
				}
			}
			return fail("应用自定义规则失败，已恢复原规则："+applyErr.Error(), http.StatusBadRequest)
		}

		effectiveLines, _ := EffectiveCustomRules(active.Source, normalized)
		m.Log("info", fmt.Sprintf("自定义规则已保存（共 %d 条，当前生效 %d 条）", len(normalized), len(effectiveLines)), "app")

		view, err := m.RulesView()
		if err != nil {
			return err
		}
		view["reloaded"] = m.PlatformSupported() && wasRunning
		out = view
		return nil
	})
	return out, err
}
