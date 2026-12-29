package clash

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	maxCustomRules    = 500
	maxRulePayloadLen = 256
	maxRulePolicyLen  = 128

	customRulesStartMarker = "# >>> Clash for fnOS 自定义规则"
	customRulesEndMarker   = "# <<< Clash for fnOS 自定义规则"
)

// CustomRule represents one user-defined routing rule prepended to runtime config.
type CustomRule struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Payload   string `json:"payload"`
	Policy    string `json:"policy"`
	NoResolve bool   `json:"noResolve"`
	Enabled   bool   `json:"enabled"`
}

// CustomRuleStore is persisted in ${TRIM_PKGVAR}/custom-rules.json.
type CustomRuleStore struct {
	Version  int          `json:"version"`
	Revision string       `json:"revision"`
	Rules    []CustomRule `json:"rules"`
}

// PolicyGroup describes a proxy-group parsed from a Clash config (including hidden groups).
type PolicyGroup struct {
	Name   string `json:"name"`
	Type   string `json:"type"`
	Hidden bool   `json:"hidden"`
}

// BuiltinPolicy describes a built-in Clash target policy.
type BuiltinPolicy struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// RuleTypeMeta describes one supported custom rule type for UI rendering and validation.
type RuleTypeMeta struct {
	Type              string `json:"type"`
	Group             string `json:"group"`
	Label             string `json:"label"`
	Placeholder       string `json:"placeholder"`
	SupportsNoResolve bool   `json:"supportsNoResolve"`
	InputMode         string `json:"inputMode"`
}

var (
	builtinPolicies = []BuiltinPolicy{
		{Value: "DIRECT", Label: "直连"},
		{Value: "REJECT", Label: "拒绝"},
		{Value: "REJECT-DROP", Label: "拒绝·丢弃"},
		{Value: "PASS", Label: "跳过"},
	}

	builtinPolicySet = map[string]bool{
		"DIRECT":      true,
		"REJECT":      true,
		"REJECT-DROP": true,
		"PASS":        true,
	}

	supportedRuleTypes = []RuleTypeMeta{
		{Type: "DOMAIN-SUFFIX", Group: "域名", Label: "域名后缀", Placeholder: "google.com", InputMode: "text"},
		{Type: "DOMAIN", Group: "域名", Label: "完整域名", Placeholder: "www.google.com", InputMode: "text"},
		{Type: "DOMAIN-KEYWORD", Group: "域名", Label: "域名关键字", Placeholder: "google", InputMode: "text"},
		{Type: "DOMAIN-WILDCARD", Group: "域名", Label: "域名通配符", Placeholder: "*.google.com", InputMode: "text"},
		{Type: "DOMAIN-REGEX", Group: "域名", Label: "域名正则", Placeholder: `^ad\..*\.example\.com$`, InputMode: "text"},
		{Type: "GEOSITE", Group: "域名", Label: "GeoSite 分类", Placeholder: "cn", InputMode: "text"},
		{Type: "IP-CIDR", Group: "IP", Label: "IPv4 网段", Placeholder: "192.168.1.0/24", SupportsNoResolve: true, InputMode: "text"},
		{Type: "IP-CIDR6", Group: "IP", Label: "IPv6 网段", Placeholder: "2001:db8::/32", SupportsNoResolve: true, InputMode: "text"},
		{Type: "IP-SUFFIX", Group: "IP", Label: "IP 后缀", Placeholder: "8.8.8.8/24", SupportsNoResolve: true, InputMode: "text"},
		{Type: "IP-ASN", Group: "IP", Label: "IP ASN", Placeholder: "13335", SupportsNoResolve: true, InputMode: "text"},
		{Type: "GEOIP", Group: "IP", Label: "GeoIP 国家/地区", Placeholder: "CN", SupportsNoResolve: true, InputMode: "text"},
		{Type: "SRC-IP-CIDR", Group: "来源", Label: "来源 IP 网段", Placeholder: "192.168.1.10/32", InputMode: "text"},
		{Type: "SRC-PORT", Group: "来源", Label: "来源端口", Placeholder: "8080 或 8000-9000", InputMode: "text"},
		{Type: "DST-PORT", Group: "端口", Label: "目标端口", Placeholder: "443 或 80/443 或 8000-9000", InputMode: "text"},
		{Type: "IN-PORT", Group: "端口", Label: "入站端口", Placeholder: "7890", InputMode: "text"},
		{Type: "PROCESS-NAME", Group: "进程", Label: "进程名", Placeholder: "curl", InputMode: "text"},
		{Type: "PROCESS-PATH", Group: "进程", Label: "进程路径", Placeholder: "/usr/bin/curl", InputMode: "text"},
		{Type: "NETWORK", Group: "其他", Label: "网络协议", Placeholder: "tcp 或 udp", InputMode: "network"},
		{Type: "RULE-SET", Group: "其他", Label: "规则集", Placeholder: "选择当前配置的 rule-provider", InputMode: "rule-set"},
	}

	ruleTypeMetaMap = func() map[string]RuleTypeMeta {
		m := make(map[string]RuleTypeMeta, len(supportedRuleTypes))
		for _, item := range supportedRuleTypes {
			m[item.Type] = item
		}
		return m
	}()

	domainPlainRe   = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	geositeNameRe   = regexp.MustCompile(`^[A-Za-z0-9._@!-]+$`)
	geoipCodeRe     = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	digitsOnlyRe    = regexp.MustCompile(`^[0-9]+$`)
	groupTypeFlowRe = regexp.MustCompile(`\btype\s*:\s*(?:"([^"]+)"|'([^']+)'|([^,}\]]+))`)
	groupHideFlowRe = regexp.MustCompile(`\bhidden\s*:\s*(true|false)\b`)
	groupPropLineRe = regexp.MustCompile(`^(name|type|hidden)\s*:\s*(.+)$`)
)

// DefaultCustomRuleStore returns an empty store with initial revision.
func DefaultCustomRuleStore() CustomRuleStore {
	return CustomRuleStore{
		Version:  1,
		Revision: RandomSecret(8),
		Rules:    []CustomRule{},
	}
}

// BuiltinPolicies returns the built-in policy options.
func BuiltinPolicies() []BuiltinPolicy {
	out := make([]BuiltinPolicy, len(builtinPolicies))
	copy(out, builtinPolicies)
	return out
}

// SupportedRuleTypes returns metadata for all supported custom rule types.
func SupportedRuleTypes() []RuleTypeMeta {
	out := make([]RuleTypeMeta, len(supportedRuleTypes))
	copy(out, supportedRuleTypes)
	return out
}

// IsBuiltinPolicy reports whether policy is a built-in Clash policy.
func IsBuiltinPolicy(policy string) bool {
	return builtinPolicySet[policy]
}

// RuleTypeSupportsNoResolve reports whether a rule type accepts the no-resolve flag.
func RuleTypeSupportsNoResolve(ruleType string) bool {
	meta, ok := ruleTypeMetaMap[ruleType]
	return ok && meta.SupportsNoResolve
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func validatePortSpec(spec string) error {
	parts := strings.Split(spec, "/")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return fail("端口格式无效", http.StatusBadRequest)
		}
		if strings.Contains(part, "-") {
			bounds := strings.Split(part, "-")
			if len(bounds) != 2 {
				return fail("端口范围格式无效："+part, http.StatusBadRequest)
			}
			a, err1 := strconv.Atoi(strings.TrimSpace(bounds[0]))
			b, err2 := strconv.Atoi(strings.TrimSpace(bounds[1]))
			if err1 != nil || err2 != nil || a < 1 || a > 65535 || b < 1 || b > 65535 || a > b {
				return fail("端口范围无效："+part, http.StatusBadRequest)
			}
		} else {
			p, err := strconv.Atoi(part)
			if err != nil || p < 1 || p > 65535 {
				return fail("端口必须是 1-65535 之间的整数："+part, http.StatusBadRequest)
			}
		}
	}
	return nil
}

// NormalizeAndValidateCustomRules normalizes, validates, and deduplicates a list of custom rules.
func NormalizeAndValidateCustomRules(input []CustomRule) ([]CustomRule, error) {
	if len(input) > maxCustomRules {
		return nil, fail(fmt.Sprintf("自定义规则数量不能超过 %d 条", maxCustomRules), http.StatusBadRequest)
	}
	out := make([]CustomRule, 0, len(input))
	seenIDs := map[string]bool{}
	seenKeys := map[string]bool{}

	for i, raw := range input {
		idx := i + 1
		ruleType := strings.ToUpper(strings.TrimSpace(raw.Type))
		meta, ok := ruleTypeMetaMap[ruleType]
		if !ok {
			return nil, fail(fmt.Sprintf("第 %d 条规则类型不支持：%s", idx, raw.Type), http.StatusBadRequest)
		}

		payload := strings.TrimSpace(raw.Payload)
		if payload == "" {
			return nil, fail(fmt.Sprintf("第 %d 条规则内容不能为空", idx), http.StatusBadRequest)
		}
		if len(payload) > maxRulePayloadLen {
			return nil, fail(fmt.Sprintf("第 %d 条规则内容长度不能超过 %d 字符", idx, maxRulePayloadLen), http.StatusBadRequest)
		}
		if hasControlChars(payload) {
			return nil, fail(fmt.Sprintf("第 %d 条规则内容不能包含控制字符或换行", idx), http.StatusBadRequest)
		}
		if ruleType != "DOMAIN-REGEX" && strings.ContainsRune(payload, ',') {
			return nil, fail(fmt.Sprintf("第 %d 条规则内容不能包含逗号", idx), http.StatusBadRequest)
		}

		if err := validateRulePayload(ruleType, &payload); err != nil {
			return nil, fail(fmt.Sprintf("第 %d 条规则：%s", idx, err.Error()), http.StatusBadRequest)
		}

		policy := strings.TrimSpace(raw.Policy)
		if policy == "" {
			return nil, fail(fmt.Sprintf("第 %d 条规则代理策略不能为空", idx), http.StatusBadRequest)
		}
		if len(policy) > maxRulePolicyLen {
			return nil, fail(fmt.Sprintf("第 %d 条规则代理策略名称过长", idx), http.StatusBadRequest)
		}
		if hasControlChars(policy) || strings.ContainsRune(policy, ',') {
			return nil, fail(fmt.Sprintf("第 %d 条规则代理策略名称包含非法字符", idx), http.StatusBadRequest)
		}

		noResolve := raw.NoResolve && meta.SupportsNoResolve

		id := strings.TrimSpace(raw.ID)
		if id == "" {
			id = RandomSecret(8)
		} else {
			safe, err := SafeID(id, "规则 ID")
			if err != nil {
				return nil, fail(fmt.Sprintf("第 %d 条规则：%s", idx, err.Error()), http.StatusBadRequest)
			}
			id = safe
		}
		if seenIDs[id] {
			id = RandomSecret(8)
		}
		seenIDs[id] = true

		dupKey := fmt.Sprintf("%s\x00%s\x00%s\x00%v", ruleType, payload, policy, noResolve)
		if seenKeys[dupKey] {
			return nil, fail(fmt.Sprintf("第 %d 条规则重复：%s,%s,%s", idx, ruleType, payload, policy), http.StatusBadRequest)
		}
		seenKeys[dupKey] = true

		out = append(out, CustomRule{
			ID:        id,
			Type:      ruleType,
			Payload:   payload,
			Policy:    policy,
			NoResolve: noResolve,
			Enabled:   raw.Enabled,
		})
	}
	return out, nil
}

func validateRulePayload(ruleType string, payload *string) error {
	val := *payload
	switch ruleType {
	case "DOMAIN", "DOMAIN-SUFFIX":
		if strings.ContainsAny(val, " \t/:") || !domainPlainRe.MatchString(val) || strings.HasSuffix(val, ".") {
			return fail("域名格式无效", http.StatusBadRequest)
		}
		if ruleType == "DOMAIN" && strings.HasPrefix(val, ".") {
			return fail("完整域名不能以点开头", http.StatusBadRequest)
		}
	case "DOMAIN-KEYWORD", "DOMAIN-WILDCARD":
		if strings.ContainsAny(val, " \t") {
			return fail("域名规则不能包含空白字符", http.StatusBadRequest)
		}
	case "DOMAIN-REGEX":
		if _, err := regexp.Compile(val); err != nil {
			return fail("正则表达式无效："+err.Error(), http.StatusBadRequest)
		}
	case "GEOSITE":
		if !geositeNameRe.MatchString(val) {
			return fail("GeoSite 名称格式无效", http.StatusBadRequest)
		}
	case "IP-CIDR":
		p, err := netip.ParsePrefix(val)
		if err != nil || !p.Addr().Is4() {
			return fail("需要合法的 IPv4 CIDR（如 192.168.1.0/24）", http.StatusBadRequest)
		}
	case "IP-CIDR6":
		p, err := netip.ParsePrefix(val)
		if err != nil || !p.Addr().Is6() {
			return fail("需要合法的 IPv6 CIDR（如 2001:db8::/32）", http.StatusBadRequest)
		}
	case "SRC-IP-CIDR", "IP-SUFFIX":
		if _, err := netip.ParsePrefix(val); err != nil {
			return fail("需要合法的 IP CIDR（如 192.168.1.0/24）", http.StatusBadRequest)
		}
	case "IP-ASN":
		if !digitsOnlyRe.MatchString(val) {
			return fail("ASN 必须是正整数", http.StatusBadRequest)
		}
		n, err := strconv.ParseUint(val, 10, 32)
		if err != nil || n == 0 {
			return fail("ASN 数值超出范围", http.StatusBadRequest)
		}
	case "GEOIP":
		if !geoipCodeRe.MatchString(val) {
			return fail("GeoIP 代码格式无效", http.StatusBadRequest)
		}
	case "DST-PORT", "SRC-PORT", "IN-PORT":
		return validatePortSpec(val)
	case "NETWORK":
		lower := strings.ToLower(val)
		if lower != "tcp" && lower != "udp" {
			return fail("网络协议仅支持 tcp 或 udp", http.StatusBadRequest)
		}
		*payload = lower
	case "PROCESS-NAME", "PROCESS-PATH", "RULE-SET":
		// Already checked non-empty, length, control chars, and no comma.
	}
	return nil
}

// FormatCustomRuleLine formats a CustomRule as a Clash rule string.
func FormatCustomRuleLine(rule CustomRule) string {
	if rule.NoResolve && RuleTypeSupportsNoResolve(rule.Type) {
		return fmt.Sprintf("%s,%s,%s,no-resolve", rule.Type, rule.Payload, rule.Policy)
	}
	return fmt.Sprintf("%s,%s,%s", rule.Type, rule.Payload, rule.Policy)
}

// ParseProxyGroups extracts top-level proxy-groups (including hidden ones) from YAML or JSON config.
func ParseProxyGroups(source string) []PolicyGroup {
	if LooksJSON(source) {
		obj, err := parseJSONObject(source)
		if err != nil {
			return []PolicyGroup{}
		}
		arr, ok := obj["proxy-groups"].([]any)
		if !ok {
			return []PolicyGroup{}
		}
		out := make([]PolicyGroup, 0, len(arr))
		seen := map[string]bool{}
		for _, item := range arr {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := m["name"].(string)
			name = strings.TrimSpace(name)
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			typ, _ := m["type"].(string)
			hidden, _ := m["hidden"].(bool)
			out = append(out, PolicyGroup{Name: name, Type: strings.TrimSpace(typ), Hidden: hidden})
		}
		return out
	}

	lines, entries := splitTopLevel(source)
	entryIdx := -1
	for i := range entries {
		if entries[i].key == "proxy-groups" {
			entryIdx = i
			break
		}
	}
	if entryIdx < 0 {
		return []PolicyGroup{}
	}
	entry := &entries[entryIdx]
	end := len(lines)
	if entryIdx+1 < len(entries) {
		end = entries[entryIdx+1].index
	}

	seen := map[string]bool{}
	out := []PolicyGroup{}
	addGroup := func(g PolicyGroup) {
		g.Name = strings.TrimSpace(g.Name)
		if g.Name == "" || seen[g.Name] {
			return
		}
		seen[g.Name] = true
		g.Type = strings.TrimSpace(g.Type)
		out = append(out, g)
	}

	parseFlowGroup := func(text string) {
		nameMatch := proxyNameFlowRe.FindStringSubmatch(text)
		if nameMatch == nil {
			return
		}
		name := strings.TrimSpace(firstNonEmpty(nameMatch[1], nameMatch[2], nameMatch[3]))
		typ := ""
		if m := groupTypeFlowRe.FindStringSubmatch(text); m != nil {
			typ = strings.TrimSpace(firstNonEmpty(m[1], m[2], m[3]))
		}
		hidden := false
		if m := groupHideFlowRe.FindStringSubmatch(text); m != nil {
			hidden = m[1] == "true"
		}
		addGroup(PolicyGroup{Name: name, Type: typ, Hidden: hidden})
	}

	raw := strings.TrimSpace(entry.raw)
	if strings.HasPrefix(raw, "[") {
		// Split flow array items by `{...}` segments.
		depth := 0
		start := -1
		for i, r := range raw {
			if r == '{' {
				if depth == 0 {
					start = i
				}
				depth++
			} else if r == '}' {
				depth--
				if depth == 0 && start >= 0 {
					parseFlowGroup(raw[start : i+1])
					start = -1
				}
			}
		}
		return out
	}
	if raw != "" && !strings.HasPrefix(raw, "#") {
		return out
	}

	type blockLine struct {
		line   string
		indent int
	}
	var block []blockLine
	baseIndent := -1
	for i := entry.index + 1; i < end; i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(leadingSpaceRe.FindString(line))
		if baseIndent < 0 || indent < baseIndent {
			baseIndent = indent
		}
		block = append(block, blockLine{line: line, indent: indent})
	}

	var current *PolicyGroup
	propIndent := -1
	flush := func() {
		if current != nil {
			addGroup(*current)
			current = nil
			propIndent = -1
		}
	}

	applyProp := func(g *PolicyGroup, rest string) {
		m := groupPropLineRe.FindStringSubmatch(rest)
		if m == nil {
			return
		}
		val := unquoteYAML(m[2])
		switch m[1] {
		case "name":
			g.Name = val
		case "type":
			g.Type = val
		case "hidden":
			g.Hidden = strings.EqualFold(val, "true")
		}
	}

	for _, item := range block {
		trimmed := strings.TrimSpace(item.line)
		if item.indent == baseIndent && strings.HasPrefix(trimmed, "-") {
			flush()
			rest := strings.TrimSpace(trimmed[1:])
			if strings.HasPrefix(rest, "{") {
				parseFlowGroup(rest)
				continue
			}
			current = &PolicyGroup{}
			if rest != "" {
				applyProp(current, rest)
			}
			continue
		}
		if current != nil && item.indent > baseIndent {
			if propIndent < 0 {
				propIndent = item.indent
			}
			if item.indent == propIndent {
				applyProp(current, trimmed)
			}
		}
	}
	flush()
	return out
}

// ParseRuleProviderNames extracts top-level rule-providers keys from YAML or JSON config.
func ParseRuleProviderNames(source string) []string {
	if LooksJSON(source) {
		obj, err := parseJSONObject(source)
		if err != nil {
			return []string{}
		}
		raw, ok := obj["rule-providers"].(map[string]any)
		if !ok {
			return []string{}
		}
		names := make([]string, 0, len(raw))
		for name := range raw {
			if strings.TrimSpace(name) != "" {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		return names
	}

	lines, entries := splitTopLevel(source)
	entryIdx := -1
	for i := range entries {
		if entries[i].key == "rule-providers" {
			entryIdx = i
			break
		}
	}
	if entryIdx < 0 {
		return []string{}
	}
	entry := &entries[entryIdx]
	end := len(lines)
	if entryIdx+1 < len(entries) {
		end = entries[entryIdx+1].index
	}
	raw := strings.TrimSpace(entry.raw)
	if raw != "" && !strings.HasPrefix(raw, "#") {
		return []string{}
	}

	type blockLine struct {
		line   string
		indent int
	}
	var block []blockLine
	baseIndent := -1
	for i := entry.index + 1; i < end; i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(leadingSpaceRe.FindString(line))
		if baseIndent < 0 || indent < baseIndent {
			baseIndent = indent
		}
		block = append(block, blockLine{line: line, indent: indent})
	}

	names := []string{}
	seen := map[string]bool{}
	for _, item := range block {
		if item.indent != baseIndent {
			continue
		}
		trimmed := strings.TrimSpace(item.line)
		if strings.HasPrefix(trimmed, "-") {
			continue
		}
		m := providerKeyRe.FindStringSubmatch(trimmed)
		if m == nil {
			continue
		}
		name := unquoteYAML(m[1])
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

// EffectiveCustomRules filters enabled custom rules against the active config source,
// returning rule lines to inject and a map of rule ID -> issue for skipped enabled rules.
func EffectiveCustomRules(source string, rules []CustomRule) ([]string, map[string]string) {
	issues := map[string]string{}
	if len(rules) == 0 {
		return nil, issues
	}
	groups := ParseProxyGroups(source)
	groupSet := make(map[string]bool, len(groups))
	for _, g := range groups {
		groupSet[g.Name] = true
	}
	providers := ParseRuleProviderNames(source)
	providerSet := make(map[string]bool, len(providers))
	for _, p := range providers {
		providerSet[p] = true
	}

	lines := make([]string, 0, len(rules))
	for _, rule := range rules {
		if !rule.Enabled {
			continue
		}
		if !IsBuiltinPolicy(rule.Policy) && !groupSet[rule.Policy] {
			issues[rule.ID] = "策略组不存在于当前配置"
			continue
		}
		if rule.Type == "RULE-SET" && !providerSet[rule.Payload] {
			issues[rule.ID] = "规则集不存在于当前配置"
			continue
		}
		lines = append(lines, FormatCustomRuleLine(rule))
	}
	return lines, issues
}

func quoteRuleScalar(line string) string {
	b, _ := json.Marshal(line)
	return string(b)
}

// InjectRules prepends custom rule lines to the top-level `rules` list in YAML or JSON config.
func InjectRules(source string, ruleLines []string) (string, error) {
	if len(ruleLines) == 0 {
		return source, nil
	}
	if LooksJSON(source) {
		obj, err := parseJSONObject(source)
		if err != nil {
			return "", err
		}
		var existing []any
		if raw, ok := obj["rules"].([]any); ok {
			existing = raw
		}
		merged := make([]any, 0, len(ruleLines)+len(existing))
		for _, r := range ruleLines {
			merged = append(merged, r)
		}
		merged = append(merged, existing...)
		obj["rules"] = merged
		return marshalJSONPretty(obj), nil
	}

	lines, entries := splitTopLevel(source)
	entryIdx := -1
	for i := range entries {
		if entries[i].key == "rules" {
			entryIdx = i
			break
		}
	}

	buildBlock := func(indent string) []string {
		out := make([]string, 0, len(ruleLines)+2)
		out = append(out, indent+customRulesStartMarker)
		for _, r := range ruleLines {
			out = append(out, indent+"- "+quoteRuleScalar(r))
		}
		out = append(out, indent+customRulesEndMarker)
		return out
	}

	if entryIdx < 0 {
		body := strings.TrimRight(strings.Join(lines, "\n"), " \t\r\n")
		out := append([]string{body, "", "rules:"}, buildBlock("  ")...)
		out = append(out, "")
		return strings.Join(out, "\n"), nil
	}
	entry := &entries[entryIdx]
	end := len(lines)
	if entryIdx+1 < len(entries) {
		end = entries[entryIdx+1].index
	}

	raw := strings.TrimSpace(entry.raw)
	if strings.HasPrefix(raw, "[") {
		header := lines[entry.index]
		openIdx := strings.Index(header, "[")
		// Check if empty flow list `rules: []` (possibly with trailing comment).
		afterOpen := strings.TrimSpace(header[openIdx+1:])
		if strings.HasPrefix(afterOpen, "]") {
			lines[entry.index] = "rules:"
			lines = insertLines(lines, entry.index+1, buildBlock("  ")...)
			return strings.Join(lines, "\n"), nil
		}
		// Non-empty flow list (single or multiline): prepend quoted rules right after `[`.
		quoted := make([]string, 0, len(ruleLines))
		for _, r := range ruleLines {
			quoted = append(quoted, quoteRuleScalar(r))
		}
		rest := header[openIdx+1:]
		if strings.TrimSpace(rest) == "" {
			// Multiline flow list: `rules: [\n  ...\n]`
			lines[entry.index] = header[:openIdx+1] + " " + strings.Join(quoted, ", ") + ","
		} else {
			lines[entry.index] = header[:openIdx+1] + strings.Join(quoted, ", ") + ", " + strings.TrimLeft(rest, " \t")
		}
		return strings.Join(lines, "\n"), nil
	}

	// Block list (or empty `rules:`): detect existing item indent (including 0-space indent).
	indent := "  "
	for i := entry.index + 1; i < end; i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "-") {
			indent = leadingSpaceRe.FindString(lines[i])
		}
		break
	}
	lines = insertLines(lines, entry.index+1, buildBlock(indent)...)
	return strings.Join(lines, "\n"), nil
}
