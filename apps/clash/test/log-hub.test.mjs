import assert from 'node:assert/strict';
import { test } from 'node:test';
import { mkdtemp, readdir, readFile, rm, symlink, utimes, writeFile } from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { LogHub } from '../src/log-hub.mjs';

test('LogHub 轮转生成时间戳归档并统计包含 extraFiles 的大小', async t => {
  const dir = await mkdtemp(path.join(os.tmpdir(), 'clash-loghub-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const logFile = path.join(dir, 'manager.log');
  const stdoutFile = path.join(dir, 'stdout.log');
  await writeFile(stdoutFile, 'stdout-line\n', { mode: 0o600 });

  let now = Date.parse('2026-12-02T01:00:00.000Z');
  const hub = new LogHub({
    file: logFile,
    fileLimit: 120,
    extraFiles: [stdoutFile],
    now: () => now,
  });
  await hub.init();

  for (let i = 0; i < 6; i += 1) {
    now += 1000;
    hub.add({ level: 'info', message: `message-${i}-${'x'.repeat(40)}`, source: 'app' });
  }
  await hub.ioQueue;

  const files = await readdir(dir);
  const archives = files.filter(name => name.startsWith('manager.log.'));
  assert.ok(archives.length >= 1, '应生成带时间戳的归档文件');

  const stats = await hub.stats();
  assert.ok(stats.bytes > 0);
  assert.equal(stats.files, 1 + archives.length + 1);
  assert.equal(stats.retentionDays, 30);
  await hub.close();
});

test('LogHub 按天数清理旧日志并支持清空全部（保留 stdout.log inode）', async t => {
  const dir = await mkdtemp(path.join(os.tmpdir(), 'clash-loghub-prune-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const logFile = path.join(dir, 'manager.log');
  const stdoutFile = path.join(dir, 'stdout.log');
  await writeFile(stdoutFile, 'old-stdout\n', { mode: 0o600 });

  // 创建一个 20 天前的归档和一个混合新旧行的活跃日志
  const oldArchive = path.join(dir, 'manager.log.2026-11-10T00-00-00-000Z');
  await writeFile(oldArchive, '2026-11-10T00:00:00.000Z [info] app: old archive\n', { mode: 0o600 });
  const oldTime = new Date('2026-11-10T00:00:00.000Z');
  await utimes(oldArchive, oldTime, oldTime);

  await writeFile(logFile, [
    '2026-11-20T00:00:00.000Z [info] app: 12-days-old',
    'continuation-line-of-old',
    '2026-12-01T00:00:00.000Z [info] app: 1-day-old',
    '',
  ].join('\n'), { mode: 0o600 });

  // 放置一个外部目标符号链接，验证不会被统计或删除
  const outsideFile = path.join(dir, 'outside.txt');
  await writeFile(outsideFile, 'keep-me', { mode: 0o600 });
  await symlink(outsideFile, path.join(dir, 'manager.log.1'));

  const now = Date.parse('2026-12-02T00:00:00.000Z');
  const hub = new LogHub({
    file: logFile,
    extraFiles: [stdoutFile],
    now: () => now,
  });
  await hub.init();
  hub.entries.push(
    { seq: 1, at: '2026-11-20T00:00:00.000Z', level: 'info', source: 'app', message: '12-days-old' },
    { seq: 2, at: '2026-12-01T00:00:00.000Z', level: 'info', source: 'app', message: '1-day-old' },
  );

  const pruned = await hub.pruneOlderThan(7);
  assert.ok(pruned.removedFiles >= 1);
  assert.equal(pruned.removedLines, 2);
  assert.equal(hub.history().length, 1);
  assert.equal(hub.history()[0].message, '1-day-old');
  assert.equal(await readFile(logFile, 'utf8'), '2026-12-01T00:00:00.000Z [info] app: 1-day-old\n');
  assert.equal(await readFile(outsideFile, 'utf8'), 'keep-me');

  const cleared = await hub.clearAll();
  assert.equal(cleared.stats.bytes, 0);
  assert.equal(hub.history().length, 0);
  assert.equal(await readFile(logFile, 'utf8'), '');
  assert.equal(await readFile(stdoutFile, 'utf8'), '');
  await hub.close();
});
