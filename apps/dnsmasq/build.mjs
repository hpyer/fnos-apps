import { build } from 'esbuild';
import { spawnSync } from 'node:child_process';
import { chmod, cp, mkdir, readFile, readdir, rm, writeFile } from 'node:fs/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { ensureEmbeddedDnsmasq } from './scripts/runtime.mjs';

const root = fileURLToPath(new URL('../../', import.meta.url));
const source = fileURLToPath(new URL('./', import.meta.url));
const target = path.join(root, 'dist', 'dnsmasq-for-fnos');
const version = /^version\s*=\s*(\d+\.\d+\.\d+)\s*$/m.exec(await readFile(path.join(source, 'native/manifest'), 'utf8'))?.[1];
if (!version) throw new Error('manifest 缺少有效版本号');

// Resolve the locked Debian 12 runtime before touching dist so a missing or
// mismatched artifact fails the build without destroying the previous output.
const runtime = await ensureEmbeddedDnsmasq();
await rm(target, { recursive: true, force: true });
await cp(path.join(source, 'native'), target, { recursive: true });
await mkdir(path.join(target, 'app/web'), { recursive: true });
await writeFile(path.join(target, 'app/version'), `version = ${version}\n`);
await writeFile(path.join(target, 'app/dnsmasq-version'), `${runtime.version}\n`);
await cp(path.join(source, 'src/web/index.html'), path.join(target, 'app/web/index.html'));
await build({
  entryPoints: [path.join(source, 'src/web/index.js'), path.join(source, 'src/web/index.css')],
  outdir: path.join(target, 'app/web'),
  bundle: true,
  platform: 'browser',
  target: 'es2022',
  format: 'esm',
  logLevel: 'warning',
});

const binDir = path.join(target, 'app/bin');
await mkdir(binDir, { recursive: true });
await cp(runtime.binary, path.join(binDir, 'dnsmasq'));
await chmod(path.join(binDir, 'dnsmasq'), 0o755);
await cp(runtime.license, path.join(binDir, 'COPYING-dnsmasq'));

for (const [archDir, goarch] of [['x64', 'amd64'], ['arm64', 'arm64']]) {
  const outDir = path.join(binDir, archDir);
  await mkdir(outDir, { recursive: true });
  const outFile = path.join(outDir, 'dnsmasq-manager');
  const result = spawnSync('go', ['build', '-trimpath', '-ldflags=-s -w', '-o', outFile, './apps/dnsmasq/cmd/dnsmasq-manager'], {
    cwd: root,
    env: { ...process.env, CGO_ENABLED: '0', GOOS: 'linux', GOARCH: goarch, GOAMD64: 'v1' },
    stdio: 'inherit',
  });
  if (result.error) throw result.error;
  if ((result.status ?? 1) !== 0) throw new Error(`Go 编译失败（linux/${goarch}）`);
  await chmod(outFile, 0o755);
}

async function normalize(directory) {
  for (const entry of await readdir(directory, { withFileTypes: true })) {
    const full = path.join(directory, entry.name);
    const relative = path.relative(target, full).split(path.sep).join('/');
    if (entry.isDirectory()) {
      await chmod(full, 0o755);
      await normalize(full);
    } else if (entry.isFile()) {
      await chmod(full, relative.startsWith('cmd/') || relative.startsWith('app/bin/') ? 0o755 : 0o644);
    }
  }
}
await normalize(target);
// normalize marks every app/bin entry executable; the licence stays readable only.
await chmod(path.join(binDir, 'COPYING-dnsmasq'), 0o644);
console.log(`已构建 ${target}（dnsmasq ${runtime.version}，${runtime.arch}）`);
