import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  ENTITY_LIMIT, HEATMAP_DAYS, RETENTION_DAYS, TOP_LIMIT, TrafficStats, classifyChains, localDateKey,
} from '../src/traffic-stats.mjs';

/** Local timestamp helper; month is 1-based for readable assertions. */
function at(year, month, day, hour = 12) {
  return new Date(year, month - 1, day, hour).getTime();
}

function addDays(ms, days) {
  const date = new Date(ms);
  date.setDate(date.getDate() + days);
  return date.getTime();
}

function seed(stats, sessions, connections = []) {
  for (const [time, up, down] of sessions) {
    stats.addSample({ session: { up, down }, connections, at: time });
  }
}

test('本地日期键按本机时区生成', () => {
  assert.equal(localDateKey(at(2026, 11, 30, 23)), '2026-11-30');
  assert.equal(localDateKey(at(2026, 1, 2, 0)), '2026-01-02');
  assert.equal(localDateKey(at(2025, 12, 31, 23)), '2025-12-31');
});

test('会话总量差分、主动重置与自动识别重置', () => {
  const stats = new TrafficStats({ now: () => at(2026, 11, 30) });
  assert.equal(stats.addSample({ session: { up: 100, down: 200 }, at: at(2026, 11, 30, 10) }), true);
  assert.deepEqual(stats.cumulative, { up: 100, down: 200 });
  stats.addSample({ session: { up: 250, down: 600 }, at: at(2026, 11, 30, 11) });
  assert.deepEqual(stats.cumulative, { up: 250, down: 600 });
  assert.equal(stats.addSample({ session: { up: 250, down: 600 }, at: at(2026, 11, 30, 12) }), false);

  stats.resetSession();
  stats.addSample({ session: { up: 50, down: 100 }, at: at(2026, 11, 30, 13) });
  assert.deepEqual(stats.cumulative, { up: 300, down: 700 });

  // Totals decreased without an explicit reset: treat as a fresh session.
  stats.addSample({ session: { up: 10, down: 20 }, at: at(2026, 11, 30, 14) });
  assert.deepEqual(stats.cumulative, { up: 310, down: 720 });
});

test('代理/直连归因与今日、昨日对比', () => {
  const stats = new TrafficStats({ now: () => at(2026, 11, 30) });
  stats.addSample({ session: { up: 100, down: 200 }, at: at(2026, 11, 29, 10) });
  stats.addSample({
    session: { up: 150, down: 500 },
    connections: [
      { up: 20, down: 120, kind: 'proxy', groups: ['节点选择'], node: '日本 01', provider: '默认订阅' },
      { up: 30, down: 180, kind: 'direct', groups: [], node: '', provider: '' },
    ],
    at: at(2026, 11, 30, 10),
  });
  const { distribution } = stats.summary();
  assert.deepEqual(distribution.today.proxy, { up: 20, down: 120 });
  assert.deepEqual(distribution.today.direct, { up: 30, down: 180 });
  assert.equal(distribution.today.up, 50);
  assert.equal(distribution.today.down, 300);
  assert.deepEqual(distribution.today.previous, { up: 100, down: 200 });
  assert.equal(distribution.month.up, 150);
  assert.equal(distribution.month.down, 500);
});

test('本月统计与上月同期对比（跨年、只取同号之前）', () => {
  const stats = new TrafficStats({ now: () => at(2026, 1, 15) });
  // Dec 10 / Dec 20 2025, then Jan 5 2026; session counters grow monotonically.
  stats.addSample({ session: { up: 1000, down: 2000 }, at: at(2025, 12, 10, 10) });
  stats.addSample({ session: { up: 1500, down: 3000 }, at: at(2025, 12, 20, 10) });
  stats.addSample({ session: { up: 2000, down: 4000 }, at: at(2026, 1, 5, 10) });
  const { distribution } = stats.summary();
  assert.deepEqual(distribution.month.proxy, { up: 0, down: 0 });
  assert.equal(distribution.month.up, 500);
  assert.equal(distribution.month.down, 1000);
  // Only Dec 1–15 counts: the Dec 10 bucket, not the Dec 20 one.
  assert.deepEqual(distribution.month.previous, { up: 1000, down: 2000 });
});

test('热力图窗口、周一开头与活跃天数', () => {
  const now = at(2026, 11, 30);
  const stats = new TrafficStats({ now: () => now });
  const inside = addDays(now, -30);
  const inside2 = addDays(now, -2);
  const outside = addDays(now, -370);
  stats.addSample({
    session: { up: 1024, down: 2048 },
    connections: [
      { up: 400, down: 600, kind: 'proxy', groups: ['Proxy'], node: 'N1', provider: 'P1' },
      { up: 624, down: 1448, kind: 'direct', groups: [], node: '', provider: '' },
    ],
    at: inside,
  });
  stats.addSample({
    session: { up: 1524, down: 2548 },
    connections: [{ up: 500, down: 500, kind: 'direct', groups: [], node: '', provider: '' }],
    at: inside2,
  });
  stats.addSample({ session: { up: 2048, down: 4096 }, at: outside });

  const heatmap = stats.summary().heatmap;
  assert.equal(heatmap.cells.length, heatmap.weeks * 7);
  assert.equal(new Date(`${heatmap.cells[0] ? heatmap.cells[0].date : heatmap.start}T00:00:00`).getDay(), 1);
  assert.equal(heatmap.end, '2026-11-30');
  assert.equal(heatmap.start, localDateKey(addDays(now, -(HEATMAP_DAYS - 1))));
  assert.ok(heatmap.weeks >= 52 && heatmap.weeks <= 54);
  assert.equal(heatmap.total, 4072);
  assert.equal(heatmap.activeDays, 2);
  assert.deepEqual(heatmap.scopes, {
    all: { total: 4072, activeDays: 2 },
    proxy: { total: 1000, activeDays: 1 },
    direct: { total: 3072, activeDays: 2 },
  });
  const insideCell = heatmap.cells.find(cell => cell?.date === localDateKey(inside));
  assert.deepEqual(insideCell, {
    date: localDateKey(inside),
    up: 1024,
    down: 2048,
    total: 3072,
    proxyUp: 400,
    proxyDown: 600,
    proxyTotal: 1000,
    directUp: 624,
    directDown: 1448,
    directTotal: 2072,
  });

  const dates = heatmap.cells.filter(Boolean).map(cell => cell.date);
  assert.ok(dates.includes(localDateKey(inside)));
  assert.equal(dates.includes(localDateKey(outside)), false);
  assert.equal(heatmap.cells.filter(cell => cell === null).length > 0, true);
  const last = heatmap.cells.filter(Boolean).at(-1);
  assert.equal(last.date, '2026-11-30');

  const months = heatmap.months.map(item => item.label);
  assert.equal(months[0], '12月');
  assert.deepEqual(months, ['12月', '1月', '2月', '3月', '4月', '5月', '6月', '7月', '8月', '9月', '10月', '11月']);
});

test('实体榜单：策略组、节点、供应商累计与排序', () => {
  const stats = new TrafficStats({ now: () => at(2026, 11, 30) });
  stats.addSample({
    session: { up: 100, down: 200 },
    connections: [
      { up: 30, down: 70, kind: 'proxy', groups: ['A', 'B'], node: 'N1', provider: 'P1' },
      { up: 20, down: 30, kind: 'proxy', groups: ['A'], node: 'N2', provider: 'P1' },
      { up: 50, down: 100, kind: 'direct', groups: [], node: '', provider: '' },
    ],
    at: at(2026, 11, 30, 10),
  });
  const { lists } = stats.summary();
  assert.deepEqual(lists.groups.map(item => [item.name, item.total]), [['A', 150], ['B', 100]]);
  assert.deepEqual(lists.nodes.map(item => [item.name, item.total]), [['N1', 100], ['N2', 50]]);
  assert.deepEqual(lists.providers.map(item => [item.name, item.total]), [['P1', 150]]);
  assert.equal(lists.nodes.some(item => item.name === 'DIRECT'), false);
});

test('榜单只返回前 20，实体总数受上限约束', () => {
  const stats = new TrafficStats({ now: () => at(2026, 11, 30) });
  for (let index = 0; index < TOP_LIMIT + 4; index += 1) {
    stats.addSample({
      session: { up: 0, down: 0 },
      connections: [{ up: index + 1, down: 0, kind: 'proxy', groups: [], node: `节点 ${index}`, provider: '' }],
      at: at(2026, 11, 30, 10),
    });
  }
  const nodes = stats.summary().lists.nodes;
  assert.equal(nodes.length, TOP_LIMIT);
  assert.equal(nodes[0].name, `节点 ${TOP_LIMIT + 3}`);
  assert.equal(nodes[0].total, TOP_LIMIT + 4);

  const many = new TrafficStats({ now: () => at(2026, 11, 30) });
  for (let index = 0; index < ENTITY_LIMIT + 10; index += 1) {
    many.addSample({
      session: { up: 0, down: 0 },
      connections: [{ up: 1, down: 0, kind: 'proxy', groups: [], node: `n${String(index).padStart(3, '0')}`, provider: '' }],
      at: at(2026, 11, 30, 10),
    });
  }
  assert.equal(Object.keys(many.snapshot().nodes).length, ENTITY_LIMIT);
});

test('快照往返与非法数据容错', () => {
  const now = at(2026, 11, 30);
  const first = new TrafficStats({ now: () => now });
  first.addSample({
    session: { up: 10, down: 20 },
    connections: [{ up: 10, down: 20, kind: 'proxy', groups: ['G'], node: 'N', provider: 'P' }],
    at: now,
  });
  const snapshot = first.snapshot();
  const second = new TrafficStats({ now: () => now });
  assert.equal(second.load(snapshot), true);
  assert.deepEqual(second.cumulative, first.cumulative);
  assert.deepEqual(second.snapshot().days, snapshot.days);
  assert.deepEqual(second.summary().lists, first.summary().lists);

  assert.equal(new TrafficStats().load(null), false);
  assert.equal(new TrafficStats().load({ version: 99 }), false);
  const tolerant = new TrafficStats({ now: () => now });
  assert.equal(tolerant.load({ version: 1, cumulative: { up: -1, down: 'x' }, days: { bad: {} }, nodes: { '': {} } }), true);
  assert.deepEqual(tolerant.cumulative, { up: 0, down: 0 });
  assert.equal(tolerant.days.size, 0);
  assert.equal(tolerant.nodes.size, 0);
});

test('日桶保留 400 天', () => {
  const now = at(2026, 11, 30);
  const stats = new TrafficStats({ now: () => now });
  const old = addDays(now, -(RETENTION_DAYS + 1));
  const kept = addDays(now, -399);
  stats.addSample({ session: { up: 1, down: 1 }, at: old });
  stats.addSample({ session: { up: 2, down: 2 }, at: kept });
  stats.addSample({ session: { up: 3, down: 3 }, at: now });
  const days = Object.keys(stats.snapshot().days);
  assert.equal(days.includes(localDateKey(old)), false);
  assert.equal(days.includes(localDateKey(kept)), true);
  assert.equal(days.includes(localDateKey(now)), true);
});

test('链归因不依赖顺序，直接与拒绝不计入实体', () => {
  const topology = {
    groups: new Set(['Proxy', 'DirectGroup']),
    nodes: new Set(['Node A']),
    providers: new Map([['Node A', 'airport']]),
  };
  assert.deepEqual(classifyChains([], topology), { kind: 'direct', groups: [], node: '', provider: '' });
  assert.deepEqual(classifyChains(['DIRECT'], topology), { kind: 'direct', groups: [], node: '', provider: '' });
  assert.deepEqual(classifyChains(['REJECT'], topology), { kind: 'direct', groups: [], node: '', provider: '' });
  assert.deepEqual(classifyChains(['DIRECT', 'DirectGroup'], topology), { kind: 'direct', groups: ['DirectGroup'], node: '', provider: '' });
  assert.deepEqual(classifyChains(['DirectGroup', 'REJECT'], topology), { kind: 'direct', groups: ['DirectGroup'], node: '', provider: '' });
  assert.deepEqual(classifyChains(['DIRECT', 'DirectGroup'], null), { kind: 'direct', groups: [], node: '', provider: '' });
  const forward = classifyChains(['Node A', 'Proxy'], topology);
  const backward = classifyChains(['Proxy', 'Node A'], topology);
  assert.deepEqual(forward, { kind: 'proxy', groups: ['Proxy'], node: 'Node A', provider: 'airport' });
  assert.deepEqual(backward, forward);
  assert.deepEqual(classifyChains(['Node A'], null), { kind: 'proxy', groups: [], node: '', provider: '' });
  assert.deepEqual(classifyChains(['Unknown'], topology), { kind: 'proxy', groups: [], node: '', provider: '' });
});
