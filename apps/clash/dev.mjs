import { spawn } from 'node:child_process';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import './build.mjs';

const source = fileURLToPath(new URL('./', import.meta.url));
const repoRoot = path.resolve(source, '../..');
const appRoot = path.resolve(repoRoot, 'dist/clash-for-fnos/app');
const assets = path.join(appRoot, 'web');

const child = spawn('go', ['run', './apps/clash/cmd/clash-manager', '--dev', '--app-root', appRoot, '--assets', assets], {
  cwd: repoRoot,
  stdio: 'inherit',
});
child.on('exit', code => process.exit(code ?? 0));
