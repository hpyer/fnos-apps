import { build } from 'esbuild';
import { spawnSync } from 'node:child_process';
import { chmod, cp, mkdir, readFile, rm, writeFile } from 'node:fs/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const source = fileURLToPath(new URL('./', import.meta.url));
const repoRoot = path.resolve(source, '../..');
const target = path.resolve(repoRoot, 'dist/nginx-for-fnos');

await rm(target, { recursive: true, force: true });
await cp(path.join(source, 'native'), target, { recursive: true });
await mkdir(path.join(target, 'app/web'), { recursive: true });

const appVersion = /^version\s*=\s*(\d+\.\d+\.\d+)\s*$/m.exec(await readFile(path.join(source, 'native/manifest'), 'utf8'))?.[1];
if (!appVersion) throw new Error('manifest 缺少有效版本号');
await writeFile(path.join(target, 'app/version'), `version = ${appVersion}\n`);

await cp(path.join(source, 'src/web/index.html'), path.join(target, 'app/web/index.html'));
await build({
  entryPoints: [path.join(source, 'src/web/index.js'), path.join(source, 'src/web/index.css')],
  outdir: path.join(target, 'app/web'),
  bundle: true,
  platform: 'browser',
  target: 'es2022',
  format: 'esm',
});

for (const [archDir, goarch] of [['x64', 'amd64'], ['arm64', 'arm64']]) {
  const outDir = path.join(target, 'app/bin', archDir);
  await mkdir(outDir, { recursive: true });
  const outFile = path.join(outDir, 'nginx-manager');
  const result = spawnSync('go', ['build', '-trimpath', '-ldflags=-s -w', '-o', outFile, './apps/nginx/cmd/nginx-manager'], {
    cwd: repoRoot,
    env: { ...process.env, CGO_ENABLED: '0', GOOS: 'linux', GOARCH: goarch, GOAMD64: 'v1' },
    stdio: 'inherit',
  });
  if (result.error) throw result.error;
  if ((result.status ?? 1) !== 0) throw new Error(`Go 编译失败（linux/${goarch}）`);
  await chmod(outFile, 0o755);
}

console.log(`已构建 ${target}`);
