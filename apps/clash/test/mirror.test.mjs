import assert from 'node:assert/strict';
import { test } from 'node:test';
import { mirrorGithubUrl, normalizeMirror, unmirrorGithubUrl } from '../src/mirror.mjs';

test('GitHub 加速地址只改写 GitHub 域名并保留原始路径', () => {
  const mirror = 'https://ghproxy.io';
  assert.equal(normalizeMirror(mirror), 'https://ghproxy.io/');
  assert.equal(
    mirrorGithubUrl('https://github.com/MetaCubeX/mihomo/releases/download/v1/a.gz', mirror),
    'https://ghproxy.io/https://github.com/MetaCubeX/mihomo/releases/download/v1/a.gz',
  );
  assert.equal(
    mirrorGithubUrl('https://raw.githubusercontent.com/a/b/main/c.yaml', mirror),
    'https://ghproxy.io/https://raw.githubusercontent.com/a/b/main/c.yaml',
  );
  assert.equal(mirrorGithubUrl('https://example.com/a', mirror), 'https://example.com/a');
  assert.equal(mirrorGithubUrl('https://ghproxy.io/https://github.com/a/b', mirror), 'https://ghproxy.io/https://github.com/a/b');
  assert.equal(unmirrorGithubUrl('https://ghproxy.io/https://github.com/a/b', mirror), 'https://github.com/a/b');
  assert.equal(mirrorGithubUrl('file:///etc/passwd', mirror), 'file:///etc/passwd');
});
