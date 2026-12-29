package clash

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

const defaultTestURL = "https://www.gstatic.com/generate_204"

var basicRules = []string{
	"IP-CIDR,127.0.0.0/8,DIRECT,no-resolve",
	"IP-CIDR,10.0.0.0/8,DIRECT,no-resolve",
	"IP-CIDR,172.16.0.0/12,DIRECT,no-resolve",
	"IP-CIDR,192.168.0.0/16,DIRECT,no-resolve",
	"GEOIP,CN,DIRECT",
	"MATCH,节点选择",
}

var readableYAMLStringRe = regexp.MustCompile("^[A-Za-z0-9\u4e00-\u9fff][A-Za-z0-9\u4e00-\u9fff ._-]*$")

// DefaultConfig returns the fresh-install Clash configuration template.
func DefaultConfig() string {
	lines := []string{
		"# Clash for fnOS 默认配置",
		"#",
		"# 使用机场订阅（推荐）：",
		"#   1. 在下方 proxy-providers → 默认订阅 → url 中填入机场的",
		"#      「Clash 提供商 / 节点列表」订阅链接（不是完整配置链接）。",
		"#   2. 保存并应用后，在「代理 → 代理提供商」查看节点，",
		"#      在「节点选择」策略组中切换出口即可。",
		"#   3. 如果机场只提供「Clash 订阅」完整配置链接，请改用「订阅」功能导入，",
		"#      应用时会自动补齐策略组和基础规则。",
		"#",
		"# 端口、局域网访问、代理模式、增强模式（TUN）和日志级别由应用接管，无需在此修改。",
		"",
		"mixed-port: 7890",
		"allow-lan: false",
		`bind-address: "*"`,
		"mode: rule",
		"log-level: info",
		"ipv6: false",
		"",
		"proxy-providers:",
		"  默认订阅:",
		"    type: http",
		`    url: ""  # ← 填入你的订阅链接`,
		"    interval: 86400",
		"    path: ./providers/default.yaml",
		"    health-check:",
		"      enable: true",
		"      url: " + defaultTestURL,
		"      interval: 600",
		"",
		"proxy-groups:",
		"  - name: 节点选择",
		"    type: select",
		"    proxies:",
		"      - 自动选择",
		"      - DIRECT",
		"    use:",
		"      - 默认订阅",
		"  - name: 自动选择",
		"    type: url-test",
		"    use:",
		"      - 默认订阅",
		"    url: " + defaultTestURL,
		"    interval: 300",
		"    tolerance: 50",
		"",
		"rules:",
	}
	for _, rule := range basicRules {
		lines = append(lines, "  - "+rule)
	}
	lines = append(lines, "")
	return strings.Join(lines, "\n")
}

// AugmentResult holds an augmented subscription config and the section names added.
type AugmentResult struct {
	Source string
	Added  []string
}

// AugmentSubscriptionConfig appends minimal proxy-groups and rules to node-list-only subscriptions.
func AugmentSubscriptionConfig(source string) AugmentResult {
	if strings.TrimSpace(source) == "" {
		return AugmentResult{Source: source, Added: []string{}}
	}
	if HasConfigSectionValue(source, "proxy-groups") || HasConfigSectionValue(source, "rules") {
		return AugmentResult{Source: source, Added: []string{}}
	}
	nodes := DirectProxies(source)
	if len(nodes) == 0 {
		return AugmentResult{Source: source, Added: []string{}}
	}
	if LooksJSON(source) {
		obj, err := parseJSONObject(source)
		if err != nil {
			return AugmentResult{Source: source, Added: []string{}}
		}
		obj["proxy-groups"] = []map[string]any{
			{"name": "节点选择", "type": "select", "proxies": []string{"自动选择", "DIRECT"}},
			{"name": "自动选择", "type": "url-test", "proxies": nodes, "url": defaultTestURL, "interval": 300, "tolerance": 50},
		}
		obj["rules"] = basicRules
		return AugmentResult{Source: marshalJSONPretty(obj), Added: []string{"proxy-groups", "rules"}}
	}

	body := strings.TrimRight(source, " \t\r\n")
	var sb strings.Builder
	sb.WriteString(body)
	sb.WriteString("\n\nproxy-groups:\n")
	sb.WriteString("  - name: 节点选择\n    type: select\n    proxies:\n      - 自动选择\n      - DIRECT\n")
	sb.WriteString("  - name: 自动选择\n    type: url-test\n    proxies:\n")
	for _, node := range nodes {
		sb.WriteString("      - ")
		sb.WriteString(yamlReadableString(node))
		sb.WriteByte('\n')
	}
	sb.WriteString(fmt.Sprintf("    url: %s\n    interval: 300\n    tolerance: 50\n\nrules:\n", defaultTestURL))
	for _, rule := range basicRules {
		sb.WriteString("  - ")
		sb.WriteString(rule)
		sb.WriteByte('\n')
	}
	return AugmentResult{Source: sb.String(), Added: []string{"proxy-groups", "rules"}}
}

func yamlReadableString(value string) string {
	if readableYAMLStringRe.MatchString(value) {
		return value
	}
	b, _ := json.Marshal(value)
	return string(b)
}
