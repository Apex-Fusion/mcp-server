// Only the maintainer needs Go. npm pack ships one self-contained archive;
// a client never runs an install hook or downloads an executable at startup.
import { execFileSync } from 'node:child_process';
import { chmodSync, copyFileSync, mkdirSync, rmSync } from 'node:fs';
import { join } from 'node:path';

const systems = { linux: 'linux', darwin: 'darwin', win32: 'windows' };
const machines = { x64: 'amd64', arm64: 'arm64' };
const targets = Object.keys(systems).flatMap(os => Object.keys(machines).map(arch => `${os}-${arch}`));
const host = `${process.platform}-${process.arch}`;
const all = process.argv.includes('--all');
if (!all && !targets.includes(host)) throw new Error(`Unsupported signer target: ${host}`);

process.chdir(import.meta.dirname);
rmSync('build', { recursive: true, force: true });
for (const target of all ? targets : [host]) {
  const [os, arch] = target.split('-');
  const out = join('build', target, os === 'win32' ? 'vector-mcp-signer.exe' : 'vector-mcp-signer');
  mkdirSync(join('build', target), { recursive: true });
  execFileSync('go', ['build', '-mod=readonly', '-buildvcs=false', '-trimpath', '-ldflags=-s -w', '-o', out, '.'], {
    stdio: 'inherit', env: { ...process.env, CGO_ENABLED: '0', GOOS: systems[os], GOARCH: machines[arch] },
  });
  chmodSync(out, 0o755);
}
copyFileSync('launcher.mjs', 'build/index.js');
chmodSync('build/index.js', 0o755);
