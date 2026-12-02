import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  changeText, configKindLabel, connectionTarget, delayLevel, delayText, formatBytes, formatClock,
  formatDateTime, formatDuration, formatTime, heatLevel, modeLabel, levelLabel, truncate,
} from '../src/web/format.mjs';

test('字节与速率格式化', () => {
  assert.equal(formatBytes(0), '0 B');
  assert.equal(formatBytes(1023), '1023 B');
  assert.equal(formatBytes(1024), '1.00 KB');
  assert.equal(formatBytes(1536), '1.50 KB');
  assert.equal(formatBytes(1024 * 1024, { rate: true }), '1.00 MB/s');
  assert.equal(formatBytes(1024 * 1024 * 1024 * 2.5), '2.50 GB');
  assert.equal(formatBytes(1024 ** 4), '1.00 TB');
  assert.equal(formatBytes(1024 ** 5), '1.00 PB');
  assert.equal(formatBytes(1024 ** 6), '1.00 EB');
  assert.equal(formatBytes(1024 ** 7), '1024 EB');
});

test('流量对比与热力等级', () => {
  assert.equal(changeText(120, 100, '对比昨日'), '↑ 20% 对比昨日');
  assert.equal(changeText(80, 100, '对比上月同期'), '↓ 20% 对比上月同期');
  assert.equal(changeText(100, 100, '对比昨日'), '持平 对比昨日');
  assert.equal(changeText(10, 0, '对比昨日'), '新增流量');
  assert.equal(changeText(0, 100, '对比昨日'), '↓ 100% 对比昨日');
  assert.equal(changeText(0, 0, '对比昨日'), '');
  assert.equal(heatLevel(0, 100), 0);
  assert.equal(heatLevel(5, 0), 0);
  assert.equal(heatLevel(1, 100), 1);
  assert.equal(heatLevel(25, 100), 1);
  assert.equal(heatLevel(26, 100), 2);
  assert.equal(heatLevel(51, 100), 3);
  assert.equal(heatLevel(100, 100), 4);
  assert.equal(heatLevel(200, 100), 4);
});

test('时长格式化覆盖秒、分、时、天', () => {
  assert.equal(formatDuration(45000), '45 秒');
  assert.equal(formatDuration(90000), '1 分 30 秒');
  assert.equal(formatDuration(3_900_000), '1 小时 5 分');
  assert.equal(formatDuration(90_000_000), '1 天 1 小时');
  assert.equal(formatDuration(-5), '0 秒');
});

test('延迟等级、模式、级别与连接目标', () => {
  assert.equal(delayLevel(0), 'none');
  assert.equal(delayLevel(120), 'good');
  assert.equal(delayLevel(500), 'warn');
  assert.equal(delayLevel(1200), 'bad');
  assert.equal(delayText(120), '120 ms');
  assert.equal(delayText(0), '—');
  assert.equal(modeLabel('rule'), '规则');
  assert.equal(modeLabel('global'), '全局');
  assert.equal(modeLabel('direct'), '直连');
  assert.equal(levelLabel('warning'), '警告');
  assert.equal(configKindLabel('subscription'), '订阅应用');
  assert.equal(connectionTarget({ host: 'example.com', port: '443' }), 'example.com:443');
  assert.equal(connectionTarget({ destination: '1.2.3.4' }), '1.2.3.4');
  assert.equal(connectionTarget(null), '—');
});

test('时间、截断与时钟', () => {
  const value = new Date(2026, 0, 2, 3, 4, 5).toISOString();
  assert.equal(formatTime(value), '1/2 03:04');
  assert.equal(formatTime('0001-01-01T00:00:00Z'), '—');
  assert.equal(formatTime(''), '—');
  assert.equal(formatClock(value), '03:04:05');
  assert.equal(formatDateTime(new Date(2026, 0, 2, 3, 4, 5, 67).toISOString()), '2026-01-02 03:04:05.067');
  assert.equal(formatDateTime(''), '—');
  assert.equal(formatDateTime('invalid'), '—');
  assert.equal(truncate('abcdef', 4), 'abc…');
  assert.equal(truncate('abc', 4), 'abc');
  assert.equal(truncate(null, 4), '');
});
