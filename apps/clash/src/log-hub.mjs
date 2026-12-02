import { createWriteStream } from 'node:fs';
import { lstat, mkdir, readdir, readFile, rename, rm, stat, truncate } from 'node:fs/promises';
import path from 'node:path';
import { redact } from './redact.mjs';
import { atomicWrite, isInside } from './storage.mjs';

const LEVELS = { debug: 0, info: 1, warning: 2, error: 3 };
const DAY_MS = 86400000;
const ISO_LINE_RE = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z)\s/;
const ARCHIVE_SUFFIX_RE = /^\d{4}-\d{2}-\d{2}T[\d-]+Z(?:-\d+)?$/;

/**
 * In-memory ring buffer and SSE fan-out for manager and core logs. Every line is
 * redacted before it reaches memory, the log file or a browser.
 */
export class LogHub {
  constructor({
    file,
    limit = 600,
    fileLimit = 2 * 1024 * 1024,
    maxArchives = 50,
    retentionDays = 30,
    extraFiles = [],
    now = Date.now,
    secrets = () => [],
  } = {}) {
    this.file = file;
    this.dir = file ? path.dirname(file) : '';
    this.baseName = file ? path.basename(file) : '';
    this.limit = limit;
    this.fileLimit = fileLimit;
    this.maxArchives = maxArchives;
    this.retentionDays = Number.isInteger(retentionDays) && retentionDays >= 1 && retentionDays <= 365 ? retentionDays : 30;
    this.extraFiles = Array.isArray(extraFiles) ? extraFiles.filter(Boolean) : [];
    this.now = typeof now === 'function' ? now : Date.now;
    this.secrets = secrets;
    this.entries = [];
    this.seq = 0;
    this.subscribers = new Set();
    this.stream = null;
    this.fileBytes = 0;
    this.ioQueue = Promise.resolve();
    this.mutatingFile = false;
    this.pendingLines = [];
  }

  serialize(task) {
    const next = this.ioQueue.then(task, task);
    this.ioQueue = next.catch(() => {});
    return next;
  }

  setRetentionDays(days) {
    if (Number.isInteger(days) && days >= 1 && days <= 365) {
      this.retentionDays = days;
    }
  }

  isManagedArchiveName(name) {
    if (!this.baseName || !name.startsWith(`${this.baseName}.`)) return false;
    const suffix = name.slice(this.baseName.length + 1);
    return suffix === '1' || ARCHIVE_SUFFIX_RE.test(suffix);
  }

  async listManagedFiles() {
    if (!this.dir) return { active: null, archives: [] };
    let entries = [];
    try {
      entries = await readdir(this.dir, { withFileTypes: true });
    } catch (error) {
      if (error.code === 'ENOENT') return { active: null, archives: [] };
      throw error;
    }
    let active = null;
    const archives = [];
    for (const entry of entries) {
      if (!entry.isFile() || entry.isSymbolicLink()) continue;
      const fullPath = path.join(this.dir, entry.name);
      if (entry.name === this.baseName) {
        active = fullPath;
      } else if (this.isManagedArchiveName(entry.name)) {
        archives.push(fullPath);
      }
    }
    archives.sort();
    return { active, archives };
  }

  async listExtraFiles() {
    if (!this.dir || !this.extraFiles.length) return [];
    const results = [];
    for (const rawTarget of this.extraFiles) {
      const target = path.resolve(rawTarget);
      if (!isInside(this.dir, target) || target === path.resolve(this.dir)) continue;
      try {
        const info = await lstat(target);
        if (info.isFile() && !info.isSymbolicLink()) {
          results.push({ path: target, info });
        }
      } catch (error) {
        if (error.code !== 'ENOENT') throw error;
      }
    }
    return results;
  }

  filterLogLines(content, cutoffMs, fallbackMs) {
    if (!content) return { text: '', keptCount: 0, removedCount: 0 };
    const hadTrailingNewline = content.endsWith('\n');
    const lines = content.split('\n');
    if (hadTrailingNewline) lines.pop();
    const kept = [];
    let removedCount = 0;
    let lastKeep = fallbackMs >= cutoffMs;
    for (const line of lines) {
      const match = ISO_LINE_RE.exec(line);
      if (match) {
        const parsed = Date.parse(match[1]);
        lastKeep = Number.isFinite(parsed) ? parsed >= cutoffMs : fallbackMs >= cutoffMs;
      }
      if (lastKeep) {
        kept.push(line);
      } else {
        removedCount += 1;
      }
    }
    const text = kept.length ? `${kept.join('\n')}${hadTrailingNewline ? '\n' : ''}` : '';
    return { text, keptCount: kept.length, removedCount };
  }

  async closeStreamUnlocked() {
    const previous = this.stream;
    this.stream = null;
    if (previous) await new Promise(resolve => previous.end(resolve)).catch(() => {});
  }

  async readStatsUnlocked() {
    let bytes = 0;
    let files = 0;
    const { active, archives } = await this.listManagedFiles();
    for (const file of [active, ...archives]) {
      if (!file) continue;
      try {
        const info = await lstat(file);
        if (info.isFile() && !info.isSymbolicLink()) {
          bytes += info.size;
          files += 1;
        }
      } catch (error) {
        if (error.code !== 'ENOENT') throw error;
      }
    }
    for (const extra of await this.listExtraFiles()) {
      bytes += extra.info.size;
      files += 1;
    }
    return { bytes, files, retentionDays: this.retentionDays };
  }

  async init() {
    if (!this.file) return;
    await mkdir(this.dir, { recursive: true, mode: 0o700 });
    try { this.fileBytes = (await stat(this.file)).size; } catch { this.fileBytes = 0; }
    if (this.fileBytes > this.fileLimit) await this.rotate();
    else this.open();
  }

  open() {
    if (!this.file) return;
    this.stream = createWriteStream(this.file, { flags: 'a', mode: 0o600 });
    this.stream.on('error', () => { this.stream = null; });
    if (this.pendingLines.length) {
      const queued = this.pendingLines.splice(0, this.pendingLines.length);
      for (const line of queued) {
        this.stream.write(line);
        this.fileBytes += Buffer.byteLength(line);
      }
      if (this.fileBytes > this.fileLimit) void this.rotate();
    }
  }

  async rotate() {
    return this.serialize(async () => {
      if (!this.file || this.fileBytes <= this.fileLimit) return;
      this.mutatingFile = true;
      try {
        await this.closeStreamUnlocked();
        const stamp = new Date(this.now()).toISOString().replace(/[:.]/g, '-');
        let target = `${this.file}.${stamp}`;
        let suffix = 0;
        while (true) {
          try {
            await lstat(target);
            suffix += 1;
            target = `${this.file}.${stamp}-${suffix}`;
          } catch (error) {
            if (error.code === 'ENOENT') break;
            throw error;
          }
        }
        await rename(this.file, target).catch(error => { if (error.code !== 'ENOENT') throw error; });
        const { archives } = await this.listManagedFiles();
        if (archives.length > this.maxArchives) {
          const excess = archives.slice(0, archives.length - this.maxArchives);
          for (const oldFile of excess) await rm(oldFile, { force: true });
        }
        this.fileBytes = 0;
      } finally {
        this.mutatingFile = false;
        this.open();
      }
    });
  }

  add({ level = 'info', message, source = 'app' } = {}) {
    const normalized = Object.hasOwn(LEVELS, level) ? level : 'info';
    const entry = {
      seq: ++this.seq,
      at: new Date(this.now()).toISOString(),
      level: normalized,
      source,
      message: redact(String(message ?? ''), this.secrets()).slice(0, 4000),
    };
    this.entries.push(entry);
    if (this.entries.length > this.limit) this.entries.splice(0, this.entries.length - this.limit);
    for (const response of this.subscribers) {
      try { response.write(`data: ${JSON.stringify(entry)}\n\n`); } catch { this.subscribers.delete(response); }
    }
    this.append(entry);
    return entry;
  }

  append(entry) {
    const line = `${entry.at} [${entry.level}] ${entry.source}: ${entry.message}\n`;
    if (this.mutatingFile) {
      if (this.file) this.pendingLines.push(line);
      return;
    }
    if (!this.stream) return;
    this.stream.write(line);
    this.fileBytes += Buffer.byteLength(line);
    if (this.fileBytes > this.fileLimit) void this.rotate();
  }

  async stats() {
    await this.ioQueue;
    if (!this.dir) return { bytes: 0, files: 0, retentionDays: this.retentionDays };
    return this.readStatsUnlocked();
  }

  async pruneOlderThan(days) {
    if (!Number.isFinite(days) || days <= 0) throw new Error('无效的日志保留天数');
    return this.serialize(async () => {
      const cutoffMs = this.now() - days * DAY_MS;
      this.entries = this.entries.filter(entry => {
        const parsed = Date.parse(entry.at);
        return !Number.isFinite(parsed) || parsed >= cutoffMs;
      });
      let removedFiles = 0;
      let removedLines = 0;
      if (this.dir) {
        const { active, archives } = await this.listManagedFiles();
        for (const archive of archives) {
          let info;
          try { info = await lstat(archive); } catch (error) { if (error.code === 'ENOENT') continue; throw error; }
          if (info.mtimeMs < cutoffMs) {
            await rm(archive, { force: true });
            removedFiles += 1;
            continue;
          }
          const content = await readFile(archive, 'utf8');
          const { text, keptCount, removedCount } = this.filterLogLines(content, cutoffMs, info.mtimeMs);
          if (keptCount === 0) {
            await rm(archive, { force: true });
            removedFiles += 1;
            removedLines += removedCount;
          } else if (removedCount > 0) {
            await atomicWrite(archive, text, 0o600);
            removedLines += removedCount;
          }
        }
        if (active) {
          this.mutatingFile = true;
          try {
            await this.closeStreamUnlocked();
            let info;
            try { info = await lstat(active); } catch (error) { if (error.code !== 'ENOENT') throw error; }
            if (info && info.isFile() && !info.isSymbolicLink()) {
              const content = await readFile(active, 'utf8');
              const { text, removedCount } = this.filterLogLines(content, cutoffMs, info.mtimeMs);
              if (removedCount > 0) {
                await atomicWrite(active, text, 0o600);
                removedLines += removedCount;
              }
            }
            try { this.fileBytes = (await stat(active)).size; } catch { this.fileBytes = 0; }
          } finally {
            this.mutatingFile = false;
            this.open();
          }
        }
        for (const extra of await this.listExtraFiles()) {
          if (extra.info.size > 0 && extra.info.mtimeMs < cutoffMs) {
            await truncate(extra.path, 0);
            removedFiles += 1;
          }
        }
      }
      return {
        removedFiles,
        removedLines,
        stats: this.dir ? await this.readStatsUnlocked() : { bytes: 0, files: 0, retentionDays: this.retentionDays },
      };
    });
  }

  async clearAll() {
    return this.serialize(async () => {
      this.entries = [];
      let removedFiles = 0;
      if (this.dir) {
        const { active, archives } = await this.listManagedFiles();
        for (const archive of archives) {
          await rm(archive, { force: true });
          removedFiles += 1;
        }
        if (active) {
          this.mutatingFile = true;
          try {
            await this.closeStreamUnlocked();
            await atomicWrite(active, '', 0o600);
            this.fileBytes = 0;
          } finally {
            this.mutatingFile = false;
            this.open();
          }
        }
        for (const extra of await this.listExtraFiles()) {
          if (extra.info.size > 0) {
            await truncate(extra.path, 0);
          }
        }
      }
      return {
        removedFiles,
        removedLines: 0,
        stats: this.dir ? await this.readStatsUnlocked() : { bytes: 0, files: 0, retentionDays: this.retentionDays },
      };
    });
  }

  history({ limit = 300, minLevel = '' } = {}) {
    const floor = Object.hasOwn(LEVELS, minLevel) ? LEVELS[minLevel] : -1;
    const result = floor < 0 ? this.entries : this.entries.filter(entry => LEVELS[entry.level] >= floor);
    return result.slice(-Math.max(1, Math.min(limit, this.limit)));
  }

  subscribe(response) {
    this.subscribers.add(response);
    return () => this.subscribers.delete(response);
  }

  async close() {
    for (const response of this.subscribers) { try { response.end(); } catch { /* already closed */ } }
    this.subscribers.clear();
    await this.serialize(async () => {
      await this.closeStreamUnlocked();
    });
  }
}
