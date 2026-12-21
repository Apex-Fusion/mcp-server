// Only the maintainer needs Go. npm pack ships one self-contained archive;
// a client never runs an install hook or downloads an executable at startup.
import { execFileSync } from 'node:child_process';
import { chmodSync, copyFileSync, mkdirSync, rmSync } from 'node:fs';
import { join } from 'node:path';

const targets = {
  'linux-x64': ['linux', 'amd64'],
  'linux-arm64': ['linux', 'arm64'],
  'linux-arm': ['linux', 'arm'],
  'darwin-x64': ['darwin', 'amd64'],
  'darwin-arm64': ['darwin', 'arm64'],
  'win32-x64': ['windows', 'amd64'],
  'win32-arm64': ['windows', 'arm64'],
  'win32-ia32': ['windows', '386'],
};
const host = `${process.platform}-${process.arch}`;
const all = process.argv.includes('--all');
if (all && process.platform === 'win32') throw new Error('Build the release on a POSIX host to preserve executable modes.');
if (!all && !Object.hasOwn(targets, host)) throw new Error(`Unsupported signer target: ${host}`);

process.chdir(import.meta.dirname);
rmSync('build', { recursive: true, force: true });
for (const target of all ? Object.keys(targets) : [host]) {
  const [GOOS, GOARCH] = targets[target];
  const out = join('build', target, GOOS === 'windows' ? 'vector-mcp-signer.exe' : 'vector-mcp-signer');
  mkdirSync(join('build', target), { recursive: true });
  const env = { ...process.env, CGO_ENABLED: '0', GOOS, GOARCH };
  if (GOARCH === 'arm') env.GOARM = '7';
  execFileSync('go', ['build', '-mod=readonly', '-buildvcs=false', '-trimpath', '-ldflags=-s -w', '-o', out, '.'], {
    stdio: 'inherit', env,
  });
  chmodSync(out, 0o755);
}
copyFileSync('launcher.mjs', 'build/index.js');
chmodSync('build/index.js', 0o755);
if (all) execFileSync(process.execPath, ['notices.mjs'], { stdio: 'inherit' });
