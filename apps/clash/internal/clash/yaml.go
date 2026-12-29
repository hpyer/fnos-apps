package clash

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

const maxConfigBytes = 2 * 1024 * 1024

var (
	blockedConfigKeys = []string{
		"external-controller", "external-controller-tls", "external-controller-pipe",
		"external-controller-unix", "external-controller-cors", "external-doh-server", "external-ui",
		"external-ui-url", "external-ui-name", "secret", "log-level",
	}
	managedNetworkKeys = []string{"mixed-port", "port", "socks-port", "allow-lan"}
	portKeyNames       = map[string]string{
		"mixed-port":  "mixed",
		"port":        "http",
		"socks-port":  "socks",
		"redir-port":  "redir",
		"tproxy-port": "tproxy",
	}

	topLevelKeyRe    = regexp.MustCompile(`^([A-Za-z0-9_.-]+)\s*:(.*)$`)
	scalarPlainRe    = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)
	leadingSpaceRe   = regexp.MustCompile(`^\s*`)
	inlineCommentRe  = regexp.MustCompile(`\s#`)
	tunEnableTrueRe  = regexp.MustCompile(`enable\s*:\s*true`)
	tunEnableLineRe  = regexp.MustCompile(`^\s+enable\s*:\s*true\s*(?:#.*)?$`)
	tunDeviceRe      = regexp.MustCompile(`device\s*:\s*["']?([^"'\s#,]+)`)
	tunDeviceLineRe  = regexp.MustCompile(`^\s+device\s*:\s*["']?([^"'\s#,]+)`)
	autoDnsMarkerRe  = regexp.MustCompile(`223\.5\.5\.5|119\.29\.29\.29|1\.1\.1\.1`)
	enableKeyLineRe  = regexp.MustCompile(`^\s*enable\s*:`)
	enableInlineRe   = regexp.MustCompile(`enable\s*:\s*(?:true|false)`)
	autoDetectLineRe = regexp.MustCompile(`^\s*auto-detect-interface\s*:`)
	autoDetectValRe  = regexp.MustCompile(`auto-detect-interface\s*:\s*(?:true|false)`)
	inlineBraceRe    = regexp.MustCompile(`\{\s*`)
	proxyNameFlowRe  = regexp.MustCompile(`\bname\s*:\s*(?:"([^"]+)"|'([^']+)'|([^,}\]]+))`)
	proxyNameLineRe  = regexp.MustCompile(`^name\s*:\s*(.+)$`)
	providerKeyRe    = regexp.MustCompile(`^(.+?)\s*:\s*(.*)$`)
	providerTypeInRe = regexp.MustCompile(`type\s*:\s*([^,}\s]+)`)
	providerPropRe   = regexp.MustCompile(`^(type|interval)\s*:\s*(.*)$`)
	indentLineRe     = regexp.MustCompile(`^(\s+)\S`)
)

// ProxyProviderDef describes a top-level proxy-providers entry.
type ProxyProviderDef struct {
	Name     string
	Type     string
	Interval int
}

// ConfigInfo holds extracted non-secret display fields from a Clash config.
type ConfigInfo struct {
	Ports      map[string]int `json:"ports"`
	AllowLan   *bool          `json:"allowLan"`
	Mode       string         `json:"mode"`
	LogLevel   string         `json:"logLevel"`
	Keys       []string       `json:"keys"`
	ProxyCount *int           `json:"proxyCount"`
	TunEnabled bool           `json:"tunEnabled"`
	TunDevice  string         `json:"tunDevice"`
}

// NetworkSettings represents app-managed proxy listening ports and LAN sharing.
type NetworkSettings struct {
	Ports    NetworkPorts `json:"ports"`
	AllowLan bool         `json:"allowLan"`
}

// NetworkPorts holds the app-managed listening ports.
type NetworkPorts struct {
	Mixed int `json:"mixed"`
	HTTP  int `json:"http"`
	Socks int `json:"socks"`
}

// HealthSettings represents app-managed latency testing options.
type HealthSettings struct {
	UnifiedDelay  bool `json:"unifiedDelay"`
	TCPConcurrent bool `json:"tcpConcurrent"`
}

// TunOverlayOptions controls TUN injection in ComposeRuntimeConfig.
type TunOverlayOptions struct {
	Enabled       bool
	InterfaceName string
	ExcludeUID    *int
	DNSServers    []string
}

// RuntimeComposeOptions configures ComposeRuntimeConfig.
type RuntimeComposeOptions struct {
	SocketPath  string
	Secret      string
	LogLevel    string
	Network     *NetworkSettings
	Health      *HealthSettings
	Mode        string
	Tun         *TunOverlayOptions
	CustomRules []CustomRule
}

type yamlTopEntry struct {
	key   string
	raw   string
	index int
	end   int
}

// LooksJSON reports whether source starts with `{` after leading whitespace.
func LooksJSON(source string) bool {
	return strings.HasPrefix(strings.TrimLeft(source, " \t\r\n"), "{")
}

func splitTopLevel(source string) ([]string, []yamlTopEntry) {
	normalized := strings.ReplaceAll(source, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	var entries []yamlTopEntry
	for i, line := range lines {
		if line == "" || line[0] == ' ' || line[0] == '\t' || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if m := topLevelKeyRe.FindStringSubmatch(line); m != nil {
			entries = append(entries, yamlTopEntry{key: m[1], raw: m[2], index: i})
		}
	}
	for i := range entries {
		end := len(lines)
		for j := entries[i].index + 1; j < len(lines); j++ {
			if strings.TrimSpace(lines[j]) == "" {
				continue
			}
			if lines[j][0] != ' ' && lines[j][0] != '\t' {
				end = j
				break
			}
		}
		for end > entries[i].index+1 && strings.TrimSpace(lines[end-1]) == "" {
			end--
		}
		entries[i].end = end
	}
	return lines, entries
}

func unquoteYAML(raw string) string {
	val := strings.TrimSpace(raw)
	if val == "" {
		return ""
	}
	quote := val[0]
	if quote == '"' || quote == '\'' {
		var sb strings.Builder
		for i := 1; i < len(val); i++ {
			c := val[i]
			if c == '\\' && quote == '"' && i+1 < len(val) {
				i++
				sb.WriteByte(val[i])
				continue
			}
			if c == quote {
				return sb.String()
			}
			sb.WriteByte(c)
		}
		return sb.String()
	}
	if loc := inlineCommentRe.FindStringIndex(val); loc != nil {
		val = val[:loc[0]]
	}
	return strings.TrimSpace(val)
}

func yamlScalar(value string) string {
	if scalarPlainRe.MatchString(value) {
		return value
	}
	b, _ := json.Marshal(value)
	return string(b)
}

func parseJSONObject(source string) (map[string]any, error) {
	var raw any
	if err := json.Unmarshal([]byte(source), &raw); err != nil {
		return nil, fail("JSON 配置解析失败："+err.Error(), http.StatusBadRequest)
	}
	obj, ok := raw.(map[string]any)
	if !ok || obj == nil {
		return nil, fail("配置必须是 JSON 对象或 YAML 映射", http.StatusBadRequest)
	}
	return obj, nil
}

func removeTopLevelKeys(source string, keys []string) []string {
	lines, entries := splitTopLevel(source)
	drop := make(map[string]bool, len(keys))
	for _, k := range keys {
		drop[k] = true
	}
	skip := make(map[int]bool)
	for _, e := range entries {
		if drop[e.key] {
			for i := e.index; i < e.end; i++ {
				skip[i] = true
			}
		}
	}
	out := make([]string, 0, len(lines))
	for i, line := range lines {
		if !skip[i] {
			out = append(out, line)
		}
	}
	return out
}

func marshalJSONPretty(obj map[string]any) string {
	data, _ := json.MarshalIndent(obj, "", "  ")
	return string(data) + "\n"
}

// ValidateConfigSource performs basic structural and size validation on a Clash config.
func ValidateConfigSource(source string) error {
	if strings.TrimSpace(source) == "" {
		return fail("配置内容不能为空", http.StatusBadRequest)
	}
	if len(source) > maxConfigBytes {
		return fail("配置内容超过 2 MiB 限制", http.StatusBadRequest)
	}
	if strings.ContainsRune(source, 0) {
		return fail("配置内容包含非法字符", http.StatusBadRequest)
	}
	if LooksJSON(source) {
		obj, err := parseJSONObject(source)
		if err != nil {
			return err
		}
		if len(obj) == 0 {
			return fail("配置不能是空对象", http.StatusBadRequest)
		}
		return nil
	}
	_, entries := splitTopLevel(source)
	if len(entries) == 0 {
		return fail("无法识别配置结构，请粘贴 Clash YAML 配置", http.StatusBadRequest)
	}
	return nil
}

// ProxyProviders extracts top-level proxy-providers names and display fields.
func ProxyProviders(source string) []ProxyProviderDef {
	if LooksJSON(source) {
		obj, err := parseJSONObject(source)
		if err != nil {
			return []ProxyProviderDef{}
		}
		raw, ok := obj["proxy-providers"].(map[string]any)
		if !ok {
			return []ProxyProviderDef{}
		}
		out := make([]ProxyProviderDef, 0, len(raw))
		for name, v := range raw {
			item, ok := v.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := item["type"].(string)
			interval := 0
			if f, ok := item["interval"].(float64); ok {
				interval = int(f)
			}
			out = append(out, ProxyProviderDef{Name: name, Type: typ, Interval: interval})
		}
		return out
	}
	lines, entries := splitTopLevel(source)
	var entry *yamlTopEntry
	for i := range entries {
		if entries[i].key == "proxy-providers" {
			entry = &entries[i]
			break
		}
	}
	if entry == nil || strings.HasPrefix(strings.TrimSpace(entry.raw), "{") {
		return []ProxyProviderDef{}
	}
	type blockLine struct {
		line   string
		indent int
	}
	var block []blockLine
	baseIndent := -1
	for i := entry.index + 1; i < entry.end; i++ {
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
	if len(block) == 0 {
		return []ProxyProviderDef{}
	}
	var providers []ProxyProviderDef
	var current *ProxyProviderDef
	propIndent := -1
	for _, item := range block {
		text := strings.TrimSpace(item.line)
		if item.indent == baseIndent {
			m := providerKeyRe.FindStringSubmatch(text)
			if m == nil {
				continue
			}
			p := ProxyProviderDef{Name: unquoteYAML(m[1])}
			if im := providerTypeInRe.FindStringSubmatch(m[2]); im != nil {
				p.Type = unquoteYAML(im[1])
			}
			providers = append(providers, p)
			current = &providers[len(providers)-1]
			propIndent = -1
		} else if current != nil {
			if propIndent < 0 {
				propIndent = item.indent
			}
			if item.indent != propIndent {
				continue
			}
			m := providerPropRe.FindStringSubmatch(text)
			if m == nil {
				continue
			}
			if m[1] == "type" {
				current.Type = unquoteYAML(m[2])
			} else {
				if iv, err := strconv.Atoi(unquoteYAML(m[2])); err == nil {
					current.Interval = iv
				}
			}
		}
	}
	out := make([]ProxyProviderDef, 0, len(providers))
	for _, p := range providers {
		if p.Name != "" {
			out = append(out, p)
		}
	}
	return out
}

// DirectProxies extracts proxy names defined directly under top-level `proxies`.
func DirectProxies(source string) []string {
	if LooksJSON(source) {
		obj, err := parseJSONObject(source)
		if err != nil {
			return []string{}
		}
		arr, ok := obj["proxies"].([]any)
		if !ok {
			return []string{}
		}
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if name, ok := m["name"].(string); ok && strings.TrimSpace(name) != "" {
				out = append(out, strings.TrimSpace(name))
			}
		}
		return out
	}
	lines, entries := splitTopLevel(source)
	var entry *yamlTopEntry
	for i := range entries {
		if entries[i].key == "proxies" {
			entry = &entries[i]
			break
		}
	}
	if entry == nil {
		return []string{}
	}
	raw := strings.TrimSpace(entry.raw)
	if strings.HasPrefix(raw, "[") {
		matches := proxyNameFlowRe.FindAllStringSubmatch(raw, -1)
		names := make([]string, 0, len(matches))
		for _, m := range matches {
			name := strings.TrimSpace(firstNonEmpty(m[1], m[2], m[3]))
			if name != "" {
				names = append(names, name)
			}
		}
		return names
	}
	if raw != "" && !strings.HasPrefix(raw, "#") {
		return []string{}
	}
	type blockLine struct {
		line   string
		indent int
	}
	var block []blockLine
	baseIndent := -1
	for i := entry.index + 1; i < entry.end; i++ {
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
	for _, item := range block {
		if item.indent != baseIndent {
			continue
		}
		text := strings.TrimSpace(item.line)
		if !strings.HasPrefix(text, "-") {
			continue
		}
		rest := strings.TrimSpace(text[1:])
		if m := proxyNameLineRe.FindStringSubmatch(rest); m != nil {
			if name := unquoteYAML(m[1]); name != "" {
				names = append(names, name)
			}
			continue
		}
		if strings.HasPrefix(rest, "{") {
			if m := proxyNameFlowRe.FindStringSubmatch(rest); m != nil {
				if name := strings.TrimSpace(firstNonEmpty(m[1], m[2], m[3])); name != "" {
					names = append(names, name)
				}
			}
		}
	}
	return names
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ParseConfigInfo extracts non-secret display metadata from a Clash config.
func ParseConfigInfo(source string) ConfigInfo {
	info := ConfigInfo{
		Ports: map[string]int{},
		Keys:  []string{},
	}
	if LooksJSON(source) {
		obj, err := parseJSONObject(source)
		if err != nil {
			return info
		}
		for k := range obj {
			info.Keys = append(info.Keys, k)
		}
		for key, name := range portKeyNames {
			if p := jsonInt(obj[key]); p > 0 && p < 65536 {
				info.Ports[name] = p
			}
		}
		if b, ok := obj["allow-lan"].(bool); ok {
			info.AllowLan = &b
		}
		if s, ok := obj["mode"].(string); ok {
			info.Mode = s
		}
		if s, ok := obj["log-level"].(string); ok {
			info.LogLevel = s
		}
		if arr, ok := obj["proxies"].([]any); ok {
			n := len(arr)
			info.ProxyCount = &n
		}
		if tun, ok := obj["tun"].(map[string]any); ok {
			if b, ok := tun["enable"].(bool); ok && b {
				info.TunEnabled = true
			}
			if dev, ok := tun["device"].(string); ok {
				info.TunDevice = dev
			}
		}
		return info
	}
	lines, entries := splitTopLevel(source)
	var tunEntry *yamlTopEntry
	for i := range entries {
		e := &entries[i]
		info.Keys = append(info.Keys, e.key)
		val := unquoteYAML(e.raw)
		if name, ok := portKeyNames[e.key]; ok {
			if p, err := strconv.Atoi(val); err == nil && p > 0 && p < 65536 {
				info.Ports[name] = p
			}
		}
		if e.key == "allow-lan" {
			b := val == "true"
			info.AllowLan = &b
		}
		if e.key == "mode" {
			info.Mode = val
		}
		if e.key == "log-level" {
			info.LogLevel = val
		}
		if e.key == "tun" {
			tunEntry = e
		}
	}
	if tunEntry != nil {
		if tunEnableTrueRe.MatchString(tunEntry.raw) {
			info.TunEnabled = true
		} else {
			for i := tunEntry.index + 1; i < tunEntry.end; i++ {
				if tunEnableLineRe.MatchString(lines[i]) {
					info.TunEnabled = true
					break
				}
			}
		}
		if m := tunDeviceRe.FindStringSubmatch(tunEntry.raw); m != nil {
			info.TunDevice = m[1]
		} else {
			for i := tunEntry.index + 1; i < tunEntry.end; i++ {
				if m := tunDeviceLineRe.FindStringSubmatch(lines[i]); m != nil {
					info.TunDevice = m[1]
					break
				}
			}
		}
	}
	return info
}

func jsonInt(v any) int {
	switch n := v.(type) {
	case float64:
		if float64(int(n)) == n {
			return int(n)
		}
	case int:
		return n
	}
	return 0
}

func tunDNSBlock(nameservers []string) string {
	servers := nameservers
	if len(servers) == 0 {
		servers = []string{"223.5.5.5", "119.29.29.29"}
	}
	var list strings.Builder
	for i, s := range servers {
		if i > 0 {
			list.WriteByte('\n')
		}
		list.WriteString("    - ")
		list.WriteString(s)
	}
	sList := list.String()
	return fmt.Sprintf("dns:\n  enable: true\n  listen: 0.0.0.0:1053\n  ipv6: false\n  enhanced-mode: fake-ip\n  fake-ip-range: 198.18.0.1/16\n  default-nameserver:\n%s\n  nameserver:\n%s\n", sList, sList)
}

// EnsureTunDNS adds or repairs an auto-generated DNS block for TUN mode.
func EnsureTunDNS(source string, nameservers []string) (string, error) {
	servers := nameservers
	if len(servers) == 0 {
		servers = []string{"223.5.5.5", "119.29.29.29"}
	}
	if LooksJSON(source) {
		obj, err := parseJSONObject(source)
		if err != nil {
			return "", err
		}
		current, _ := obj["dns"].(map[string]any)
		if current != nil {
			raw, _ := json.Marshal(current)
			if !autoDnsMarkerRe.Match(raw) {
				return source, nil
			}
		}
		merged := map[string]any{}
		for k, v := range current {
			merged[k] = v
		}
		merged["enable"] = true
		merged["listen"] = "0.0.0.0:1053"
		merged["ipv6"] = false
		merged["enhanced-mode"] = "fake-ip"
		merged["fake-ip-range"] = "198.18.0.1/16"
		merged["default-nameserver"] = servers
		merged["nameserver"] = servers
		obj["dns"] = merged
		return marshalJSONPretty(obj), nil
	}
	block := tunDNSBlock(servers)
	lines, entries := splitTopLevel(source)
	var entry *yamlTopEntry
	for i := range entries {
		if entries[i].key == "dns" {
			entry = &entries[i]
			break
		}
	}
	if entry == nil {
		return strings.TrimRight(source, " \t\r\n") + "\n" + block, nil
	}
	existing := strings.Join(lines[entry.index:entry.end], "\n")
	if !autoDnsMarkerRe.MatchString(existing) {
		return source, nil
	}
	blockLines := strings.Split(strings.TrimSuffix(block, "\n"), "\n")
	next := make([]string, 0, len(lines)-(entry.end-entry.index)+len(blockLines))
	next = append(next, lines[:entry.index]...)
	next = append(next, blockLines...)
	next = append(next, lines[entry.end:]...)
	return strings.TrimRight(strings.Join(next, "\n"), " \t\r\n") + "\n", nil
}

// SetTunEnabled updates tun.enable while preserving the rest of the configuration.
func SetTunEnabled(source string, enabled bool, interfaceName string, excludeUID *int) (string, error) {
	if LooksJSON(source) {
		obj, err := parseJSONObject(source)
		if err != nil {
			return "", err
		}
		tun := map[string]any{}
		if existing, ok := obj["tun"].(map[string]any); ok {
			for k, v := range existing {
				tun[k] = v
			}
		}
		tun["enable"] = enabled
		if enabled {
			if _, ok := tun["auto-route"]; !ok {
				tun["auto-route"] = true
			}
			if interfaceName != "" {
				tun["auto-detect-interface"] = false
			} else if _, ok := tun["auto-detect-interface"]; !ok {
				tun["auto-detect-interface"] = true
			}
			if _, ok := tun["dns-hijack"]; !ok {
				tun["dns-hijack"] = []string{"any:53"}
			}
			if _, ok := tun["stack"]; !ok {
				tun["stack"] = "system"
			}
			if excludeUID != nil {
				if _, ok := tun["exclude-uid"]; !ok {
					tun["exclude-uid"] = []int{*excludeUID}
				}
			}
		}
		obj["tun"] = tun
		if interfaceName != "" {
			obj["interface-name"] = interfaceName
		}
		return marshalJSONPretty(obj), nil
	}

	lines, entries := splitTopLevel(source)
	var entry *yamlTopEntry
	for i := range entries {
		if entries[i].key == "tun" {
			entry = &entries[i]
			break
		}
	}
	if entry == nil {
		detect := "true"
		if interfaceName != "" {
			detect = "false"
		}
		exclude := ""
		if excludeUID != nil {
			exclude = fmt.Sprintf("  exclude-uid:\n    - %d\n", *excludeUID)
		}
		block := fmt.Sprintf("%s\ntun:\n  enable: %v\n  stack: system\n  auto-route: true\n  auto-detect-interface: %s\n  dns-hijack:\n    - any:53\n%s",
			strings.TrimRight(source, " \t\r\n"), enabled, detect, exclude)
		if interfaceName != "" {
			return SetTopLevel(block, "interface-name", interfaceName)
		}
		return block, nil
	}

	if strings.HasPrefix(strings.TrimSpace(entry.raw), "{") {
		raw := entry.raw
		if enableInlineRe.MatchString(raw) {
			raw = enableInlineRe.ReplaceAllString(raw, fmt.Sprintf("enable: %v", enabled))
		} else {
			raw = inlineBraceRe.ReplaceAllString(raw, fmt.Sprintf("{ enable: %v, ", enabled))
		}
		if enabled {
			if !strings.Contains(raw, "auto-route") {
				raw = inlineBraceRe.ReplaceAllString(raw, "{ auto-route: true, ")
			}
			if interfaceName != "" {
				if autoDetectValRe.MatchString(raw) {
					raw = autoDetectValRe.ReplaceAllString(raw, "auto-detect-interface: false")
				} else {
					raw = inlineBraceRe.ReplaceAllString(raw, "{ auto-detect-interface: false, ")
				}
			} else if !strings.Contains(raw, "auto-detect-interface") {
				raw = inlineBraceRe.ReplaceAllString(raw, "{ auto-detect-interface: true, ")
			}
			if !strings.Contains(raw, "dns-hijack") {
				raw = inlineBraceRe.ReplaceAllString(raw, "{ dns-hijack: [any:53], ")
			}
			if !strings.Contains(raw, "stack") {
				raw = inlineBraceRe.ReplaceAllString(raw, "{ stack: system, ")
			}
			if excludeUID != nil && !strings.Contains(raw, "exclude-uid") {
				raw = inlineBraceRe.ReplaceAllString(raw, fmt.Sprintf("{ exclude-uid: [%d], ", *excludeUID))
			}
		}
		lines[entry.index] = "tun:" + raw
		result := strings.TrimRight(strings.Join(lines, "\n"), " \t\r\n") + "\n"
		if interfaceName != "" {
			return SetTopLevel(result, "interface-name", interfaceName)
		}
		return result, nil
	}

	indent := "  "
	for i := entry.index + 1; i < entry.end; i++ {
		if m := indentLineRe.FindStringSubmatch(lines[i]); m != nil {
			indent = m[1]
			break
		}
	}
	replaced := false
	for i := entry.index + 1; i < entry.end; i++ {
		if enableKeyLineRe.MatchString(lines[i]) {
			lines[i] = fmt.Sprintf("%senable: %v", indent, enabled)
			replaced = true
			break
		}
	}
	end := entry.end
	if !replaced {
		lines = insertLines(lines, entry.index+1, fmt.Sprintf("%senable: %v", indent, enabled))
		end++
	}
	if enabled {
		body := lines[entry.index+1 : end]
		hasKey := func(k string) bool {
			re := regexp.MustCompile(`^\s+` + regexp.QuoteMeta(k) + `\s*:`)
			for _, l := range body {
				if re.MatchString(l) {
					return true
				}
			}
			return false
		}
		var additions []string
		if !hasKey("stack") {
			additions = append(additions, indent+"stack: system")
		}
		if !hasKey("auto-route") {
			additions = append(additions, indent+"auto-route: true")
		}
		if !hasKey("auto-detect-interface") {
			val := "true"
			if interfaceName != "" {
				val = "false"
			}
			additions = append(additions, indent+"auto-detect-interface: "+val)
		}
		if !hasKey("dns-hijack") {
			additions = append(additions, indent+"dns-hijack:", indent+"  - any:53")
		}
		if excludeUID != nil && !hasKey("exclude-uid") {
			additions = append(additions, indent+"exclude-uid:", fmt.Sprintf("%s  - %d", indent, *excludeUID))
		}
		if len(additions) > 0 {
			lines = insertLines(lines, entry.index+1, additions...)
			end += len(additions)
		}
	}
	if interfaceName != "" {
		for i := entry.index + 1; i < end && i < len(lines); i++ {
			if autoDetectLineRe.MatchString(lines[i]) {
				lines[i] = autoDetectValRe.ReplaceAllString(lines[i], "auto-detect-interface: false")
			}
		}
	}
	result := strings.TrimRight(strings.Join(lines, "\n"), " \t\r\n") + "\n"
	if interfaceName != "" {
		return SetTopLevel(result, "interface-name", interfaceName)
	}
	return result, nil
}

func insertLines(lines []string, pos int, additions ...string) []string {
	out := make([]string, 0, len(lines)+len(additions))
	out = append(out, lines[:pos]...)
	out = append(out, additions...)
	out = append(out, lines[pos:]...)
	return out
}

// HasTopLevel reports whether a top-level key exists in JSON or YAML.
func HasTopLevel(source, key string) bool {
	if LooksJSON(source) {
		obj, err := parseJSONObject(source)
		if err != nil {
			return false
		}
		_, ok := obj[key]
		return ok
	}
	_, entries := splitTopLevel(source)
	for _, e := range entries {
		if e.key == key {
			return true
		}
	}
	return false
}

// HasConfigSectionValue reports whether a top-level mapping/list key exists and is non-empty.
func HasConfigSectionValue(source, key string) bool {
	if LooksJSON(source) {
		obj, err := parseJSONObject(source)
		if err != nil {
			return false
		}
		val, ok := obj[key]
		if !ok || val == nil {
			return false
		}
		switch v := val.(type) {
		case []any:
			return len(v) > 0
		case map[string]any:
			return len(v) > 0
		default:
			return strings.TrimSpace(fmt.Sprint(v)) != ""
		}
	}
	lines, entries := splitTopLevel(source)
	for _, e := range entries {
		if e.key != key {
			continue
		}
		raw := strings.TrimSpace(e.raw)
		if raw != "" && !strings.HasPrefix(raw, "#") {
			if strings.HasPrefix(raw, "[") {
				return strings.TrimSpace(strings.Trim(raw, "[]")) != ""
			}
			return true
		}
		for i := e.index + 1; i < e.end; i++ {
			t := strings.TrimSpace(lines[i])
			if t != "" && !strings.HasPrefix(t, "#") {
				return true
			}
		}
		return false
	}
	return false
}

// TopLevelValue returns the string value of a top-level scalar key, or "".
func TopLevelValue(source, key string) string {
	if LooksJSON(source) {
		obj, err := parseJSONObject(source)
		if err != nil {
			return ""
		}
		v, ok := obj[key]
		if !ok || v == nil {
			return ""
		}
		return fmt.Sprint(v)
	}
	_, entries := splitTopLevel(source)
	for _, e := range entries {
		if e.key == key {
			return unquoteYAML(e.raw)
		}
	}
	return ""
}

// SetTopLevel replaces one top-level scalar without re-serializing the entire YAML config.
func SetTopLevel(source, key, value string) (string, error) {
	if LooksJSON(source) {
		obj, err := parseJSONObject(source)
		if err != nil {
			return "", err
		}
		obj[key] = value
		return marshalJSONPretty(obj), nil
	}
	lines := removeTopLevelKeys(source, []string{key})
	return strings.TrimRight(strings.Join(lines, "\n"), " \t\r\n") + fmt.Sprintf("\n%s: %s\n", key, yamlScalar(value)), nil
}

// ComposeRuntimeConfig strips blocked keys and overlays app-managed controller, network, health, mode, and TUN settings.
func ComposeRuntimeConfig(source string, opts RuntimeComposeOptions) (string, error) {
	if opts.SocketPath == "" {
		return "", fail("缺少 Controller Socket 路径", http.StatusBadRequest)
	}
	logLevel := opts.LogLevel
	if logLevel == "" {
		logLevel = "info"
	}
	validMode := ""
	if opts.Mode == "rule" || opts.Mode == "global" || opts.Mode == "direct" {
		validMode = opts.Mode
	}
	blocked := append([]string{}, blockedConfigKeys...)
	if opts.Network != nil {
		blocked = append(blocked, managedNetworkKeys...)
	}
	if opts.Health != nil {
		blocked = append(blocked, "unified-delay", "tcp-concurrent")
	}
	if validMode != "" {
		blocked = append(blocked, "mode")
	}

	var composed string
	if LooksJSON(source) {
		obj, err := parseJSONObject(source)
		if err != nil {
			return "", err
		}
		for _, k := range blocked {
			delete(obj, k)
		}
		obj["external-controller-unix"] = opts.SocketPath
		obj["secret"] = opts.Secret
		obj["log-level"] = logLevel
		if opts.Network != nil {
			obj["mixed-port"] = opts.Network.Ports.Mixed
			if opts.Network.Ports.HTTP > 0 {
				obj["port"] = opts.Network.Ports.HTTP
			} else {
				delete(obj, "port")
			}
			if opts.Network.Ports.Socks > 0 {
				obj["socks-port"] = opts.Network.Ports.Socks
			} else {
				delete(obj, "socks-port")
			}
			obj["allow-lan"] = opts.Network.AllowLan
		}
		if opts.Health != nil {
			obj["unified-delay"] = opts.Health.UnifiedDelay
			obj["tcp-concurrent"] = opts.Health.TCPConcurrent
		}
		if validMode != "" {
			obj["mode"] = validMode
		}
		composed = marshalJSONPretty(obj)
	} else {
		kept := removeTopLevelKeys(source, blocked)
		body := strings.TrimRight(strings.Join(kept, "\n"), " \t\r\n")
		lines := []string{
			body,
			"",
			"# 以下字段由 Clash for fnOS 托管，修改后会在下次启动或应用配置时被覆盖。",
			"external-controller-unix: " + yamlScalar(opts.SocketPath),
			"secret: " + yamlScalar(opts.Secret),
			"log-level: " + yamlScalar(logLevel),
		}
		if opts.Network != nil {
			lines = append(lines, fmt.Sprintf("mixed-port: %d", opts.Network.Ports.Mixed))
			if opts.Network.Ports.HTTP > 0 {
				lines = append(lines, fmt.Sprintf("port: %d", opts.Network.Ports.HTTP))
			}
			if opts.Network.Ports.Socks > 0 {
				lines = append(lines, fmt.Sprintf("socks-port: %d", opts.Network.Ports.Socks))
			}
			lines = append(lines, fmt.Sprintf("allow-lan: %v", opts.Network.AllowLan))
		}
		if opts.Health != nil {
			lines = append(lines, fmt.Sprintf("unified-delay: %v", opts.Health.UnifiedDelay))
			lines = append(lines, fmt.Sprintf("tcp-concurrent: %v", opts.Health.TCPConcurrent))
		}
		if validMode != "" {
			lines = append(lines, "mode: "+validMode)
		}
		lines = append(lines, "")
		composed = strings.Join(lines, "\n")
	}

	if opts.Tun != nil {
		var err error
		if opts.Tun.Enabled {
			composed, err = SetTunEnabled(composed, true, opts.Tun.InterfaceName, opts.Tun.ExcludeUID)
			if err != nil {
				return "", err
			}
			composed, err = EnsureTunDNS(composed, opts.Tun.DNSServers)
			if err != nil {
				return "", err
			}
		} else if HasTopLevel(composed, "tun") {
			composed, err = SetTunEnabled(composed, false, "", nil)
			if err != nil {
				return "", err
			}
		}
	}
	if len(opts.CustomRules) > 0 {
		ruleLines, _ := EffectiveCustomRules(composed, opts.CustomRules)
		if len(ruleLines) > 0 {
			var err error
			composed, err = InjectRules(composed, ruleLines)
			if err != nil {
				return "", err
			}
		}
	}
	return composed, nil
}
