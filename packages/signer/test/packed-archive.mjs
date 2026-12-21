import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdirSync, readFileSync } from 'node:fs';
import { join } from 'node:path';

// Keep the release matrix independent of build.mjs. A missing build target
// must not also disappear from the check.
const unixTargets = ['linux-x64', 'linux-arm64', 'linux-arm', 'darwin-x64', 'darwin-arm64'];
const windowsTargets = ['win32-x64', 'win32-arm64', 'win32-ia32'];
const posixExecutables = new Set([
  'package/build/index.js',
  ...unixTargets.map(target => `package/build/${target}/vector-mcp-signer`),
]);
const metadata = ['package/package.json', 'package/build/index.js', 'package/build/THIRD-PARTY-NOTICES.txt'];
const expectedFiles = [
  ...posixExecutables,
  ...windowsTargets.map(target => `package/build/${target}/vector-mcp-signer.exe`),
  'package/package.json', 'package/README.md', 'package/LICENSE.md', 'package/build/THIRD-PARTY-NOTICES.txt',
].sort();

export function inspectArchive(archive, scratch) {
  // GNU tar and bsdtar (tar.exe on Windows) report the stored Unix mode.
  // Do not infer it from files extracted onto the host filesystem.
  const tar = (...args) => execFileSync(process.platform === 'win32' ? 'tar.exe' : 'tar', args, {
    encoding: 'utf8', env: { ...process.env, LC_ALL: 'C', TAR_OPTIONS: '' },
  });
  const paths = tar('-tzf', archive).replace(/\r?\n$/, '').split(/\r?\n/);
  assert.deepEqual(paths.toSorted(), expectedFiles, 'Incomplete or unexpected signer archive file list');
  const details = tar('--numeric-owner', '-tvzf', archive).replace(/\r?\n$/, '').split(/\r?\n/);
  assert.equal(details.length, paths.length);
  for (const [i, path] of paths.entries()) {
    // GNU tar uses uid/gid. bsdtar puts link count, uid and gid in separate columns.
    const match = /^(-\S{9})\s+(?:\d+\/\d+|\d+\s+\d+\s+\d+)\s+(\d+)\s/.exec(details[i]);
    assert.ok(match && Number(match[2]) > 0 && details[i].endsWith(` ${path}`), `Expected a nonempty regular file: ${path}`);
    if (posixExecutables.has(path)) {
      assert.equal(match[1], '-rwxr-xr-x', `Expected mode 0755 in the archive: ${path}`);
    }
  }

  mkdirSync(scratch);
  tar('-xzf', archive, '-C', scratch, ...metadata);
  const manifest = JSON.parse(readFileSync(join(scratch, metadata[0]), 'utf8'));
  assert.equal(manifest.name, '@apexfusion/vector-mcp-signer');
  assert.equal(typeof manifest.version, 'string');
  assert.ok(manifest.version);
  assert.deepEqual(manifest.bin, { 'vector-mcp-signer': './build/index.js' });
  assert.equal(manifest.type, 'module');
  assert.equal(manifest.license, 'Apache-2.0');
  assert.equal(manifest.engines?.node, '>=22');
  for (const field of ['dependencies', 'optionalDependencies', 'peerDependencies', 'bundledDependencies', 'bundleDependencies']) {
    assert.ok(manifest[field] === undefined, `Unexpected runtime dependency field: ${field}`);
  }
  for (const hook of ['preinstall', 'install', 'postinstall']) {
    assert.ok(manifest.scripts?.[hook] === undefined, `Unexpected install script: ${hook}`);
  }

  const launcher = readFileSync(join(scratch, metadata[1]), 'utf8');
  const source = readFileSync(new URL('../launcher.mjs', import.meta.url), 'utf8').replaceAll('\r\n', '\n');
  assert.ok(launcher === source && launcher.startsWith('#!/usr/bin/env node\n'), 'The archive must contain the Node launcher');

  const notices = readFileSync(join(scratch, metadata[2]), 'utf8');
  assert.match(notices, /^Vector MCP Signer third-party notices\r?\n/);
  assert.match(notices, /^Go standard library \(go[^\r\n]+\)$/m);
  assert.match(notices, /^golang\.org\/x\/crypto@[^\r\n]+$/m);
  assert.match(notices, /^github\.com\/btcsuite\/btcd\/btcutil@[^\r\n]+$/m);
  assert.match(notices, /^github\.com\/modelcontextprotocol\/go-sdk@[^\r\n]+$/m);
  return manifest;
}
