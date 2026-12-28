import { spawn } from 'node:child_process';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import './build.mjs';

const source = fileURLToPath(new URL('./', import.meta.url));
const repoRoot = path.resolve(source, '../..');
const assets = path.resolve(repoRoot, 'dist/nginx-for-fnos/app/web');

const child = spawn('go', ['run', './apps/nginx/cmd/nginx-manager', '--dev', '--assets', assets], {
  cwd: repoRoot,
  stdio: 'inherit',
});
child.on('exit', code => process.exit(code ?? 0));
