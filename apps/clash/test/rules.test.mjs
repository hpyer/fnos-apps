import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  formatHitCount, formatRuleCount, getRuleTypeMeta, moveItem, policyKind, policyLabel,
  ruleText, validateRulePayload,
} from '../src/web/rules.mjs';

test('策略显示名称与类型', () => {
  assert.equal(policyLabel('DIRECT'), '直连');
  assert.equal(policyLabel('REJECT'), '拒绝');
  assert.equal(policyLabel('REJECT-DROP'), '拒绝·丢弃');
  assert.equal(policyLabel('PASS'), '跳过');
  assert.equal(policyLabel('人工智能'), '人工智能');
  assert.equal(policyKind('DIRECT'), 'direct');
  assert.equal(policyKind('REJECT'), 'reject');
  assert.equal(policyKind('PASS'), 'pass');
  assert.equal(policyKind('人工智能'), 'group');
});

test('规则内容校验', () => {
  assert.equal(validateRulePayload('DOMAIN-SUFFIX', ' google.com ').ok, true);
  assert.equal(validateRulePayload('DOMAIN-SUFFIX', ' google.com ').value, 'google.com');
  assert.equal(validateRulePayload('DOMAIN', '.google.com').ok, false);
  assert.equal(validateRulePayload('DOMAIN-SUFFIX', 'bad,domain').ok, false);
  assert.equal(validateRulePayload('DOMAIN-REGEX', '^a{1,3}\\.example\\.com$').ok, true);
  assert.equal(validateRulePayload('DOMAIN-REGEX', '[broken').ok, false);
  assert.equal(validateRulePayload('IP-CIDR', '192.168.1.0/24').ok, true);
  assert.equal(validateRulePayload('IP-CIDR', '2001:db8::/32').ok, false);
  assert.equal(validateRulePayload('IP-CIDR6', '2001:db8::/32').ok, true);
  assert.equal(validateRulePayload('IP-ASN', '13335').ok, true);
  assert.equal(validateRulePayload('IP-ASN', 'abc').ok, false);
  assert.equal(validateRulePayload('DST-PORT', '80/443/8000-9000').ok, true);
  assert.equal(validateRulePayload('DST-PORT', '9000-8000').ok, false);
  assert.equal(validateRulePayload('NETWORK', 'UDP').value, 'udp');
  assert.equal(validateRulePayload('NETWORK', 'icmp').ok, false);
  assert.equal(validateRulePayload('MATCH', 'DIRECT').ok, false);
});

test('规则格式化、排序与计数显示', () => {
  assert.equal(getRuleTypeMeta('IP-CIDR').supportsNoResolve, true);
  assert.equal(getRuleTypeMeta('DOMAIN-SUFFIX').supportsNoResolve, false);
  assert.equal(ruleText({ type: 'IP-CIDR', payload: '10.0.0.0/8', policy: 'DIRECT', noResolve: true }), 'IP-CIDR,10.0.0.0/8,DIRECT,no-resolve');
  assert.equal(ruleText({ type: 'DOMAIN-SUFFIX', payload: 'google.com', policy: 'DIRECT', noResolve: true }), 'DOMAIN-SUFFIX,google.com,DIRECT');
  assert.deepEqual(moveItem(['a', 'b', 'c'], 2, 1), ['a', 'c', 'b']);
  assert.deepEqual(moveItem(['a', 'b', 'c'], 0, -1), ['a', 'b', 'c']);
  assert.equal(formatRuleCount(-1), '—');
  assert.equal(formatRuleCount(0), '—');
  assert.equal(formatRuleCount(128), '128');
  assert.equal(formatHitCount(null), '—');
  assert.equal(formatHitCount(0), '0');
  assert.equal(formatHitCount(1545), '1545');
});
