export const BUILTIN_POLICIES = [
  { value: 'DIRECT', label: '直连' },
  { value: 'REJECT', label: '拒绝' },
  { value: 'REJECT-DROP', label: '拒绝·丢弃' },
  { value: 'PASS', label: '跳过' },
];

export const RULE_TYPE_GROUPS = ['域名', 'IP', '来源', '端口', '进程', '其他'];

export const RULE_TYPES = [
  { type: 'DOMAIN-SUFFIX', group: '域名', label: '域名后缀', placeholder: 'google.com', supportsNoResolve: false, inputMode: 'text' },
  { type: 'DOMAIN', group: '域名', label: '完整域名', placeholder: 'www.google.com', supportsNoResolve: false, inputMode: 'text' },
  { type: 'DOMAIN-KEYWORD', group: '域名', label: '域名关键字', placeholder: 'google', supportsNoResolve: false, inputMode: 'text' },
  { type: 'DOMAIN-WILDCARD', group: '域名', label: '域名通配符', placeholder: '*.google.com', supportsNoResolve: false, inputMode: 'text' },
  { type: 'DOMAIN-REGEX', group: '域名', label: '域名正则', placeholder: '^ad\\..*\\.example\\.com$', supportsNoResolve: false, inputMode: 'text' },
  { type: 'GEOSITE', group: '域名', label: 'GeoSite 分类', placeholder: 'cn', supportsNoResolve: false, inputMode: 'text' },
  { type: 'IP-CIDR', group: 'IP', label: 'IPv4 网段', placeholder: '192.168.1.0/24', supportsNoResolve: true, inputMode: 'text' },
  { type: 'IP-CIDR6', group: 'IP', label: 'IPv6 网段', placeholder: '2001:db8::/32', supportsNoResolve: true, inputMode: 'text' },
  { type: 'IP-SUFFIX', group: 'IP', label: 'IP 后缀', placeholder: '8.8.8.8/24', supportsNoResolve: true, inputMode: 'text' },
  { type: 'IP-ASN', group: 'IP', label: 'IP ASN', placeholder: '13335', supportsNoResolve: true, inputMode: 'text' },
  { type: 'GEOIP', group: 'IP', label: 'GeoIP 国家/地区', placeholder: 'CN', supportsNoResolve: true, inputMode: 'text' },
  { type: 'SRC-IP-CIDR', group: '来源', label: '来源 IP 网段', placeholder: '192.168.1.10/32', supportsNoResolve: false, inputMode: 'text' },
  { type: 'SRC-PORT', group: '来源', label: '来源端口', placeholder: '8080 或 8000-9000', supportsNoResolve: false, inputMode: 'text' },
  { type: 'DST-PORT', group: '端口', label: '目标端口', placeholder: '443 或 80/443 或 8000-9000', supportsNoResolve: false, inputMode: 'text' },
  { type: 'IN-PORT', group: '端口', label: '入站端口', placeholder: '7890', supportsNoResolve: false, inputMode: 'text' },
  { type: 'PROCESS-NAME', group: '进程', label: '进程名', placeholder: 'curl', supportsNoResolve: false, inputMode: 'text' },
  { type: 'PROCESS-PATH', group: '进程', label: '进程路径', placeholder: '/usr/bin/curl', supportsNoResolve: false, inputMode: 'text' },
  { type: 'NETWORK', group: '其他', label: '网络协议', placeholder: 'tcp 或 udp', supportsNoResolve: false, inputMode: 'network' },
  { type: 'RULE-SET', group: '其他', label: '规则集', placeholder: '选择当前配置的 rule-provider', supportsNoResolve: false, inputMode: 'rule-set' },
];

const RULE_TYPE_MAP = new Map(RULE_TYPES.map(item => [item.type, item]));
const BUILTIN_LABEL_MAP = new Map(BUILTIN_POLICIES.map(item => [item.value, item.label]));

const DOMAIN_PLAIN_RE = /^[A-Za-z0-9._-]+$/;
const GEOSITE_RE = /^[A-Za-z0-9._@!-]+$/;
const GEOIP_RE = /^[A-Za-z0-9._-]+$/;
const DIGITS_RE = /^[0-9]+$/;

export function getRuleTypeMeta(type) {
  return RULE_TYPE_MAP.get(String(type || '').toUpperCase()) || RULE_TYPES[0];
}

export function policyLabel(name) {
  const key = String(name || '');
  return BUILTIN_LABEL_MAP.get(key) || key || '—';
}

export function policyKind(name) {
  if (name === 'DIRECT') return 'direct';
  if (name === 'REJECT' || name === 'REJECT-DROP') return 'reject';
  if (name === 'PASS') return 'pass';
  return 'group';
}

function hasControlChars(text) {
  for (let i = 0; i < text.length; i += 1) {
    const code = text.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return true;
  }
  return false;
}

function isValidIPv4(ip) {
  const parts = ip.split('.');
  if (parts.length !== 4) return false;
  return parts.every(part => {
    if (!/^\d{1,3}$/.test(part)) return false;
    if (part.length > 1 && part.startsWith('0')) return false;
    const n = Number(part);
    return n >= 0 && n <= 255;
  });
}

function isValidIPv6(ip) {
  if (!ip || ip.includes(':::')) return false;
  const halves = ip.split('::');
  if (halves.length > 2) return false;
  const left = halves[0] ? halves[0].split(':') : [];
  const right = halves[1] ? halves[1].split(':') : [];
  const isHex = seg => /^[0-9a-fA-F]{1,4}$/.test(seg);
  if (!left.every(isHex) || !right.every(isHex)) return false;
  if (halves.length === 1) return left.length === 8;
  return left.length + right.length < 8;
}

function isValidCIDR(value, version = 'any') {
  const slash = value.indexOf('/');
  if (slash <= 0 || slash !== value.lastIndexOf('/')) return false;
  const ip = value.slice(0, slash);
  const maskStr = value.slice(slash + 1);
  if (!DIGITS_RE.test(maskStr)) return false;
  const mask = Number(maskStr);
  if (version !== 'v6' && isValidIPv4(ip)) return mask >= 0 && mask <= 32;
  if (version !== 'v4' && isValidIPv6(ip)) return mask >= 0 && mask <= 128;
  return false;
}

function validatePortSpec(spec) {
  const parts = spec.split('/');
  for (const raw of parts) {
    const part = raw.trim();
    if (!part) return '端口格式无效';
    if (part.includes('-')) {
      const bounds = part.split('-');
      if (bounds.length !== 2) return `端口范围格式无效：${part}`;
      const a = Number(bounds[0].trim());
      const b = Number(bounds[1].trim());
      if (!Number.isInteger(a) || !Number.isInteger(b) || a < 1 || a > 65535 || b < 1 || b > 65535 || a > b) {
        return `端口范围无效：${part}`;
      }
    } else {
      if (!DIGITS_RE.test(part)) return `端口必须是 1-65535 之间的整数：${part}`;
      const p = Number(part);
      if (p < 1 || p > 65535) return `端口必须是 1-65535 之间的整数：${part}`;
    }
  }
  return '';
}

export function validateRulePayload(type, rawPayload) {
  const ruleType = String(type || '').toUpperCase();
  if (!RULE_TYPE_MAP.has(ruleType)) {
    return { ok: false, value: '', error: '不支持的规则类型' };
  }
  const value = String(rawPayload ?? '').trim();
  if (!value) {
    return { ok: false, value, error: '请输入规则内容' };
  }
  if (value.length > 256) {
    return { ok: false, value, error: '规则内容不能超过 256 个字符' };
  }
  if (hasControlChars(value)) {
    return { ok: false, value, error: '规则内容不能包含控制字符或换行' };
  }
  if (ruleType !== 'DOMAIN-REGEX' && value.includes(',')) {
    return { ok: false, value, error: '规则内容不能包含逗号' };
  }

  switch (ruleType) {
    case 'DOMAIN':
    case 'DOMAIN-SUFFIX':
      if (/[\s/:]/.test(value) || !DOMAIN_PLAIN_RE.test(value) || value.endsWith('.')) {
        return { ok: false, value, error: '域名格式无效' };
      }
      if (ruleType === 'DOMAIN' && value.startsWith('.')) {
        return { ok: false, value, error: '完整域名不能以点开头' };
      }
      break;
    case 'DOMAIN-KEYWORD':
    case 'DOMAIN-WILDCARD':
      if (/\s/.test(value)) {
        return { ok: false, value, error: '域名规则不能包含空白字符' };
      }
      break;
    case 'DOMAIN-REGEX':
      try {
        new RegExp(value);
      } catch {
        return { ok: false, value, error: '正则表达式语法无效' };
      }
      break;
    case 'GEOSITE':
      if (!GEOSITE_RE.test(value)) {
        return { ok: false, value, error: 'GeoSite 名称格式无效' };
      }
      break;
    case 'IP-CIDR':
      if (!isValidCIDR(value, 'v4')) {
        return { ok: false, value, error: '需要合法的 IPv4 CIDR（如 192.168.1.0/24）' };
      }
      break;
    case 'IP-CIDR6':
      if (!isValidCIDR(value, 'v6')) {
        return { ok: false, value, error: '需要合法的 IPv6 CIDR（如 2001:db8::/32）' };
      }
      break;
    case 'SRC-IP-CIDR':
    case 'IP-SUFFIX':
      if (!isValidCIDR(value, 'any')) {
        return { ok: false, value, error: '需要合法的 IP CIDR（如 192.168.1.0/24）' };
      }
      break;
    case 'IP-ASN': {
      if (!DIGITS_RE.test(value)) {
        return { ok: false, value, error: 'ASN 必须是正整数' };
      }
      const n = Number(value);
      if (!Number.isSafeInteger(n) || n <= 0 || n > 4294967295) {
        return { ok: false, value, error: 'ASN 数值超出范围' };
      }
      break;
    }
    case 'GEOIP':
      if (!GEOIP_RE.test(value)) {
        return { ok: false, value, error: 'GeoIP 代码格式无效' };
      }
      break;
    case 'DST-PORT':
    case 'SRC-PORT':
    case 'IN-PORT': {
      const err = validatePortSpec(value);
      if (err) return { ok: false, value, error: err };
      break;
    }
    case 'NETWORK': {
      const lower = value.toLowerCase();
      if (lower !== 'tcp' && lower !== 'udp') {
        return { ok: false, value, error: '网络协议仅支持 tcp 或 udp' };
      }
      return { ok: true, value: lower, error: '' };
    }
    default:
      break;
  }
  return { ok: true, value, error: '' };
}

export function ruleText(rule) {
  if (!rule) return '';
  const meta = getRuleTypeMeta(rule.type);
  const parts = [rule.type, rule.payload, rule.policy];
  if (rule.noResolve && meta.supportsNoResolve) parts.push('no-resolve');
  return parts.join(',');
}

export function moveItem(list, from, to) {
  const next = list.slice();
  if (from < 0 || from >= next.length || to < 0 || to >= next.length || from === to) return next;
  const [item] = next.splice(from, 1);
  next.splice(to, 0, item);
  return next;
}

export function formatRuleCount(size) {
  return typeof size === 'number' && size > 0 ? String(size) : '—';
}

export function formatHitCount(hitCount) {
  return typeof hitCount === 'number' && Number.isFinite(hitCount) ? String(hitCount) : '—';
}
