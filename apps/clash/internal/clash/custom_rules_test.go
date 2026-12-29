package clash

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseProxyGroupsAndRuleProviders(t *testing.T) {
	yamlSrc := `
mixed-port: 7890
proxy-groups:
  - name: "节点选择"
    type: select
    proxies:
      - DIRECT
  - name: 隐藏策略组
    type: url-test
    hidden: true
    proxies:
      - DIRECT
  - { name: 'InlineGroup', type: fallback, hidden: true }
rule-providers:
  AdBlock:
    type: http
    behavior: domain
  "Custom Set":
    type: file
    behavior: classical
rules:
  - MATCH,节点选择
`
	groups := ParseProxyGroups(yamlSrc)
	if len(groups) != 3 {
		t.Fatalf("expected 3 groups, got %+v", groups)
	}
	if groups[0].Name != "节点选择" || groups[0].Hidden {
		t.Fatalf("unexpected group[0]: %+v", groups[0])
	}
	if groups[1].Name != "隐藏策略组" || groups[1].Type != "url-test" || !groups[1].Hidden {
		t.Fatalf("unexpected group[1]: %+v", groups[1])
	}
	if groups[2].Name != "InlineGroup" || groups[2].Type != "fallback" || !groups[2].Hidden {
		t.Fatalf("unexpected group[2]: %+v", groups[2])
	}

	providers := ParseRuleProviderNames(yamlSrc)
	if len(providers) != 2 || providers[0] != "AdBlock" || providers[1] != "Custom Set" {
		t.Fatalf("unexpected rule providers: %+v", providers)
	}

	// JSON config
	jsonSrc := `{"proxy-groups":[{"name":"Proxy","type":"select"},{"name":"HiddenG","type":"url-test","hidden":true}],"rule-providers":{"SetA":{},"SetB":{}},"rules":["MATCH,Proxy"]}`
	jGroups := ParseProxyGroups(jsonSrc)
	if len(jGroups) != 2 || !jGroups[1].Hidden || jGroups[1].Name != "HiddenG" {
		t.Fatalf("unexpected JSON groups: %+v", jGroups)
	}
	jProviders := ParseRuleProviderNames(jsonSrc)
	if len(jProviders) != 2 || jProviders[0] != "SetA" || jProviders[1] != "SetB" {
		t.Fatalf("unexpected JSON rule providers: %+v", jProviders)
	}
}

func TestNormalizeAndValidateCustomRules(t *testing.T) {
	valid := []CustomRule{
		{Type: "domain-suffix", Payload: " google.com ", Policy: "DIRECT", Enabled: true},
		{Type: "IP-CIDR", Payload: "192.168.1.0/24", Policy: "DIRECT", NoResolve: true, Enabled: true},
		{Type: "IP-CIDR6", Payload: "2001:db8::/32", Policy: "REJECT", NoResolve: true, Enabled: true},
		{Type: "DST-PORT", Payload: "80/443/8000-9000", Policy: "DIRECT", Enabled: true},
		{Type: "NETWORK", Payload: "UDP", Policy: "REJECT", Enabled: true},
		{Type: "IP-ASN", Payload: "13335", Policy: "DIRECT", NoResolve: true, Enabled: true},
		{Type: "DOMAIN-REGEX", Payload: `^a{1,3}\.example\.com$`, Policy: "REJECT", Enabled: true},
		{Type: "DOMAIN", Payload: "example.org", Policy: "DIRECT", NoResolve: true, Enabled: false}, // NoResolve stripped
	}
	out, err := NormalizeAndValidateCustomRules(valid)
	if err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}
	if len(out) != len(valid) {
		t.Fatalf("expected %d rules, got %d", len(valid), len(out))
	}
	if out[0].Type != "DOMAIN-SUFFIX" || out[0].Payload != "google.com" || out[0].ID == "" {
		t.Fatalf("unexpected normalized rule[0]: %+v", out[0])
	}
	if out[4].Payload != "udp" {
		t.Fatalf("expected normalized lowercase udp, got %q", out[4].Payload)
	}
	if out[7].NoResolve {
		t.Fatalf("expected noResolve stripped for DOMAIN rule")
	}

	// Invalid cases
	invalidCases := [][]CustomRule{
		{{Type: "MATCH", Payload: "DIRECT", Policy: "DIRECT", Enabled: true}},
		{{Type: "AND", Payload: "((DST-PORT,443))", Policy: "REJECT", Enabled: true}},
		{{Type: "DOMAIN-SUFFIX", Payload: "", Policy: "DIRECT", Enabled: true}},
		{{Type: "DOMAIN-SUFFIX", Payload: "bad,domain", Policy: "DIRECT", Enabled: true}},
		{{Type: "DOMAIN-SUFFIX", Payload: "line1\nline2", Policy: "DIRECT", Enabled: true}},
		{{Type: "DOMAIN", Payload: ".google.com", Policy: "DIRECT", Enabled: true}},
		{{Type: "DOMAIN-REGEX", Payload: "[invalid", Policy: "DIRECT", Enabled: true}},
		{{Type: "IP-CIDR", Payload: "2001:db8::/32", Policy: "DIRECT", Enabled: true}},
		{{Type: "IP-CIDR6", Payload: "192.168.1.0/24", Policy: "DIRECT", Enabled: true}},
		{{Type: "IP-ASN", Payload: "abc", Policy: "DIRECT", Enabled: true}},
		{{Type: "DST-PORT", Payload: "9000-8000", Policy: "DIRECT", Enabled: true}},
		{{Type: "DST-PORT", Payload: "70000", Policy: "DIRECT", Enabled: true}},
		{{Type: "NETWORK", Payload: "icmp", Policy: "DIRECT", Enabled: true}},
		{{Type: "DOMAIN-SUFFIX", Payload: "google.com", Policy: "", Enabled: true}},
		{{Type: "DOMAIN-SUFFIX", Payload: strings.Repeat("a", 257), Policy: "DIRECT", Enabled: true}},
		{
			{Type: "DOMAIN-SUFFIX", Payload: "google.com", Policy: "DIRECT", Enabled: true},
			{Type: "DOMAIN-SUFFIX", Payload: "google.com", Policy: "DIRECT", Enabled: false},
		},
	}
	for i, tc := range invalidCases {
		if _, err := NormalizeAndValidateCustomRules(tc); err == nil {
			t.Fatalf("case %d: expected error for %+v", i, tc)
		}
	}

	// Max count check
	tooMany := make([]CustomRule, maxCustomRules+1)
	for i := range tooMany {
		tooMany[i] = CustomRule{Type: "DOMAIN", Payload: "d" + string(rune('a'+i%26)) + ".example.com", Policy: "DIRECT", Enabled: true}
	}
	if _, err := NormalizeAndValidateCustomRules(tooMany); err == nil {
		t.Fatalf("expected error for > %d rules", maxCustomRules)
	}
}

func TestEffectiveCustomRules(t *testing.T) {
	src := `
proxy-groups:
  - name: Proxy
    type: select
  - name: HiddenGroup
    type: select
    hidden: true
rule-providers:
  AdBlock:
    type: http
rules:
  - MATCH,Proxy
`
	rules := []CustomRule{
		{ID: "r1", Type: "DOMAIN-SUFFIX", Payload: "google.com", Policy: "HiddenGroup", Enabled: true},
		{ID: "r2", Type: "DOMAIN-SUFFIX", Payload: "disabled.com", Policy: "MissingGroup", Enabled: false},
		{ID: "r3", Type: "DOMAIN-SUFFIX", Payload: "missing.com", Policy: "MissingGroup", Enabled: true},
		{ID: "r4", Type: "RULE-SET", Payload: "AdBlock", Policy: "REJECT", Enabled: true},
		{ID: "r5", Type: "RULE-SET", Payload: "MissingSet", Policy: "REJECT", Enabled: true},
		{ID: "r6", Type: "IP-CIDR", Payload: "10.0.0.0/8", Policy: "DIRECT", NoResolve: true, Enabled: true},
	}
	lines, issues := EffectiveCustomRules(src, rules)
	if len(lines) != 3 {
		t.Fatalf("expected 3 effective lines, got %v", lines)
	}
	if lines[0] != "DOMAIN-SUFFIX,google.com,HiddenGroup" || lines[1] != "RULE-SET,AdBlock,REJECT" || lines[2] != "IP-CIDR,10.0.0.0/8,DIRECT,no-resolve" {
		t.Fatalf("unexpected effective lines: %v", lines)
	}
	if issues["r2"] != "" {
		t.Fatalf("disabled rule should not have issue: %q", issues["r2"])
	}
	if issues["r3"] != "策略组不存在于当前配置" {
		t.Fatalf("expected missing group issue for r3, got %q", issues["r3"])
	}
	if issues["r5"] != "规则集不存在于当前配置" {
		t.Fatalf("expected missing rule-set issue for r5, got %q", issues["r5"])
	}
}

func TestInjectRulesVariants(t *testing.T) {
	custom := []string{
		"DOMAIN-SUFFIX,google.com,DIRECT",
		`DOMAIN-REGEX,^a:b#c"d$,REJECT`,
	}

	cases := []struct {
		name  string
		input string
		check func(t *testing.T, out string)
	}{
		{
			name:  "2-space block list with comment",
			input: "mode: rule\nrules:\n  # existing comment\n  - MATCH,DIRECT\n",
			check: func(t *testing.T, out string) {
				idxCustom := strings.Index(out, `  - "DOMAIN-SUFFIX,google.com,DIRECT"`)
				idxMatch := strings.Index(out, "  - MATCH,DIRECT")
				if idxCustom < 0 || idxMatch < 0 || idxCustom > idxMatch {
					t.Fatalf("expected 2-space custom rule before MATCH:\n%s", out)
				}
				if !strings.Contains(out, `  - "DOMAIN-REGEX,^a:b#c\"d$,REJECT"`) {
					t.Fatalf("special chars not safely JSON-quoted:\n%s", out)
				}
			},
		},
		{
			name:  "4-space block list",
			input: "rules:\n    - MATCH,DIRECT\n",
			check: func(t *testing.T, out string) {
				if !strings.Contains(out, `    - "DOMAIN-SUFFIX,google.com,DIRECT"`) {
					t.Fatalf("expected 4-space indent:\n%s", out)
				}
			},
		},
		{
			name:  "0-space block list",
			input: "rules:\n- MATCH,DIRECT\n",
			check: func(t *testing.T, out string) {
				if !strings.Contains(out, "\n- \"DOMAIN-SUFFIX,google.com,DIRECT\"\n") {
					t.Fatalf("expected 0-space indent:\n%s", out)
				}
			},
		},
		{
			name:  "empty flow list",
			input: "mode: rule\nrules: []\n",
			check: func(t *testing.T, out string) {
				if !strings.Contains(out, "rules:\n  "+customRulesStartMarker+"\n  - \"DOMAIN-SUFFIX,google.com,DIRECT\"") {
					t.Fatalf("expected block list replacing []:\n%s", out)
				}
			},
		},
		{
			name:  "single-line flow list",
			input: "rules: [MATCH,DIRECT]\n",
			check: func(t *testing.T, out string) {
				if !strings.HasPrefix(out, `rules: ["DOMAIN-SUFFIX,google.com,DIRECT", "DOMAIN-REGEX,^a:b#c\"d$,REJECT", MATCH,DIRECT]`) {
					t.Fatalf("unexpected single-line flow result:\n%s", out)
				}
			},
		},
		{
			name:  "multiline flow list",
			input: "rules: [\n  \"MATCH,DIRECT\"\n]\n",
			check: func(t *testing.T, out string) {
				if !strings.Contains(out, `rules: [ "DOMAIN-SUFFIX,google.com,DIRECT",`) {
					t.Fatalf("unexpected multiline flow result:\n%s", out)
				}
			},
		},
		{
			name:  "missing rules section",
			input: "mode: rule\nproxies: []\n",
			check: func(t *testing.T, out string) {
				if !strings.Contains(out, "\nrules:\n  "+customRulesStartMarker+"\n  - \"DOMAIN-SUFFIX,google.com,DIRECT\"") {
					t.Fatalf("expected appended rules section:\n%s", out)
				}
			},
		},
		{
			name:  "JSON config",
			input: `{"mode":"rule","rules":["MATCH,DIRECT"]}`,
			check: func(t *testing.T, out string) {
				var obj map[string]any
				if err := json.Unmarshal([]byte(out), &obj); err != nil {
					t.Fatalf("invalid JSON output: %v\n%s", err, out)
				}
				arr, _ := obj["rules"].([]any)
				if len(arr) != 3 || arr[0] != custom[0] || arr[1] != custom[1] || arr[2] != "MATCH,DIRECT" {
					t.Fatalf("unexpected JSON rules: %+v", arr)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := InjectRules(tc.input, custom)
			if err != nil {
				t.Fatalf("InjectRules failed: %v", err)
			}
			tc.check(t, out)
		})
	}
}

func TestManagerCustomRulesSaveRollbackAndRevision(t *testing.T) {
	m, _ := setupClashFixture(t)

	// Save a default config containing a hidden group.
	cfgSrc := "mixed-port: 7890\nmode: rule\nproxies: []\nproxy-groups:\n  - name: Main\n    type: select\n    proxies: [DIRECT]\n  - name: SecretGroup\n    type: select\n    hidden: true\n    proxies: [DIRECT]\nrules:\n  - MATCH,Main\n"
	if _, err := m.SaveConfig(cfgSrc); err != nil {
		t.Fatalf("SaveConfig failed: %v", err)
	}

	view, err := m.RulesView()
	if err != nil {
		t.Fatalf("RulesView failed: %v", err)
	}
	rev, _ := view["revision"].(string)
	if rev == "" {
		t.Fatalf("expected non-empty initial revision")
	}

	// Save two custom rules, one targeting the hidden group.
	saved, err := m.SaveCustomRules(context.Background(), rev, []CustomRule{
		{Type: "DOMAIN-SUFFIX", Payload: "google.com", Policy: "SecretGroup", Enabled: true},
		{Type: "IP-CIDR", Payload: "192.168.1.0/24", Policy: "DIRECT", NoResolve: true, Enabled: true},
	})
	if err != nil {
		t.Fatalf("SaveCustomRules failed: %v", err)
	}
	if saved["injected"] != 2 {
		t.Fatalf("expected 2 injected rules, got %v", saved["injected"])
	}
	newRev, _ := saved["revision"].(string)
	if newRev == "" || newRev == rev {
		t.Fatalf("expected updated revision, old=%q new=%q", rev, newRev)
	}

	// Verify runtime preview includes injected rules.
	cfgView, err := m.ReadConfig()
	if err != nil {
		t.Fatal(err)
	}
	rt := cfgView["runtime"].(map[string]any)["source"].(string)
	if !strings.Contains(rt, `"DOMAIN-SUFFIX,google.com,SecretGroup"`) {
		t.Fatalf("runtime preview missing custom rule:\n%s", rt)
	}

	// Stale revision must return 409 conflict.
	if _, err := m.SaveCustomRules(context.Background(), rev, []CustomRule{}); err == nil {
		t.Fatalf("expected conflict error on stale revision")
	} else {
		var appErr *AppError
		if !errors.As(err, &appErr) || appErr.Status != http.StatusConflict {
			t.Fatalf("expected 409 AppError, got %v", err)
		}
	}

	// Validation failure from mihomo -t must preserve previous rules.
	origRun := m.Run
	m.Run = func(ctx context.Context, bin string, args []string, opts CommandOptions) (string, error) {
		if len(args) > 0 && args[0] == "-t" {
			return "", errors.New("mock mihomo -t failure")
		}
		return origRun(ctx, bin, args, opts)
	}
	if _, err := m.SaveCustomRules(context.Background(), newRev, []CustomRule{
		{Type: "DOMAIN", Payload: "broken.example", Policy: "DIRECT", Enabled: true},
	}); err == nil {
		t.Fatalf("expected mihomo -t failure")
	}
	m.Run = origRun

	// Previous rules must still be intact.
	afterFail, err := m.RulesView()
	if err != nil {
		t.Fatal(err)
	}
	if afterFail["revision"] != newRev || afterFail["injected"] != 2 {
		t.Fatalf("rules not preserved after failed save: %+v", afterFail)
	}

	// HTTP endpoint check: GET /api/rules & POST /api/rules/save
	h, err := NewHandler(m, ServeOptions{AssetsDir: "../../src/web"}, "")
	if err != nil {
		t.Fatal(err)
	}
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, newClashAdminReq(http.MethodGet, "/api/rules", nil))
	if getRec.Code != http.StatusOK || !strings.Contains(getRec.Body.String(), `"SecretGroup"`) {
		t.Fatalf("GET /api/rules unexpected: code=%d body=%s", getRec.Code, getRec.Body.String())
	}

	payload, _ := json.Marshal(map[string]any{
		"revision": newRev,
		"rules": []map[string]any{
			{"type": "DOMAIN-SUFFIX", "payload": "openai.com", "policy": "DIRECT", "enabled": true},
		},
	})
	postReq := newClashAdminReq(http.MethodPost, "/api/rules/save", payload)
	postReq.Header.Set("X-Fnos-Request", "1")
	postReq.Header.Set("Content-Type", "application/json")
	postRec := httptest.NewRecorder()
	h.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusOK || !strings.Contains(postRec.Body.String(), `"openai.com"`) {
		t.Fatalf("POST /api/rules/save unexpected: code=%d body=%s", postRec.Code, postRec.Body.String())
	}
}

func TestRuntimeRulesMergesRuleProviderCounts(t *testing.T) {
	rulesData := map[string]any{
		"rules": []any{
			map[string]any{"index": float64(0), "type": "DomainSuffix", "payload": "google.com", "proxy": "DIRECT", "size": float64(-1), "extra": map[string]any{"hitCount": float64(3)}},
			map[string]any{"index": float64(1), "type": "RuleSet", "payload": "AdBlock", "proxy": "REJECT", "size": float64(-1), "extra": map[string]any{"hitCount": float64(1545)}},
			map[string]any{"index": float64(2), "type": "GeoIP", "payload": "CN", "proxy": "DIRECT", "size": float64(8200)},
		},
	}
	rpData := map[string]any{
		"providers": map[string]any{
			"AdBlock": map[string]any{"name": "AdBlock", "ruleCount": float64(116729)},
		},
	}

	res := buildRuntimeRulesResponse(rulesData, rpData, 1)
	rules := res["rules"].([]map[string]any)
	if len(rules) != 3 {
		t.Fatalf("expected 3 rules, got %d", len(rules))
	}
	if rules[0]["size"] != -1 || rules[0]["custom"] != true {
		t.Fatalf("unexpected rule[0]: %+v", rules[0])
	}
	if rules[1]["size"] != 116729 || rules[1]["custom"] != false {
		t.Fatalf("expected RuleSet AdBlock size 116729 from /providers/rules, got %+v", rules[1])
	}
	if rules[2]["size"] != 8200 {
		t.Fatalf("expected GeoIP size 8200, got %v", rules[2]["size"])
	}
}
