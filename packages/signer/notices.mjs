// Run after building the npm release binaries. The binaries select the modules;
// Go's package list identifies the source directories that supply their notices.
import { execFileSync } from 'node:child_process';
import { readFileSync, readdirSync, writeFileSync } from 'node:fs';
import { dirname, isAbsolute, join, relative, resolve, sep } from 'node:path';

const targets = Object.entries({
  'darwin-arm64': ['darwin', 'arm64'],
  'darwin-x64': ['darwin', 'amd64'],
  'linux-arm': ['linux', 'arm'],
  'linux-arm64': ['linux', 'arm64'],
  'linux-x64': ['linux', 'amd64'],
  'win32-arm64': ['windows', 'arm64'],
  'win32-ia32': ['windows', '386'],
  'win32-x64': ['windows', 'amd64'],
});
const binaries = targets.map(([target, [os]]) =>
  join('build', target, os === 'windows' ? 'vector-mcp-signer.exe' : 'vector-mcp-signer'));
const offline = { ...process.env, GOPROXY: 'off', GONOPROXY: 'none', GOFLAGS: ' ' };

function go(args, env = offline) {
  return execFileSync('go', args, {
    cwd: import.meta.dirname, env, encoding: 'utf8', maxBuffer: 16 * 1024 * 1024,
    stdio: ['ignore', 'pipe', 'inherit'],
  });
}

// Go writes consecutive indented objects. Only the top-level opening braces
// start in column one.
function objects(output) {
  return output.trim().split(/\n(?={)/).map(text => JSON.parse(text));
}

function contains(root, path) {
  const rel = relative(root, path);
  return !isAbsolute(rel) && rel !== '..' && !rel.startsWith(`..${sep}`);
}

function section(title, root) {
  return { title, root, files: new Map(), scanned: new Map() };
}

function addFile(part, file) {
  const name = relative(part.root, file).split(sep).join('/');
  if (part.files.has(name)) return;
  const text = readFileSync(file, 'utf8').replace(/\r\n/g, '\n').trimEnd();
  if (!text) throw new Error(`Empty notice for ${part.title}: ${name}`);
  part.files.set(name, text);
}

const licenseName = /^(?:licen[cs]e|copying|unlicense)(?:\.(?:txt|md|rst))?$/i;
const noticeName = /^(?:notice|copyright|patents|third[-_ ]party[-_ ]notices?)(?:\.(?:txt|md|rst))?$/i;

function scanDirectory(part, dir) {
  if (part.scanned.has(dir)) return part.scanned.get(dir);
  let hasLicense = false;
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    if (!entry.isFile() && !entry.isSymbolicLink()) continue;
    const isLicense = licenseName.test(entry.name);
    if (!isLicense && !noticeName.test(entry.name)) continue;
    addFile(part, join(dir, entry.name));
    hasLicense ||= isLicense;
  }
  part.scanned.set(dir, hasLicense);
  return hasLicense;
}

function collect(part, dir, licenseRoot = part.root) {
  if (!contains(licenseRoot, dir)) throw new Error(`Unexpected source directory for ${part.title}: ${dir}`);
  if (!scanDirectory(part, licenseRoot)) throw new Error(`Missing license for ${part.title}: ${licenseRoot}`);
  for (let current = resolve(dir); !part.scanned.has(current); current = dirname(current)) {
    scanDirectory(part, current);
  }
}

const { GOVERSION, GOROOT, GOMODCACHE } = JSON.parse(go(['env', '-json', 'GOVERSION', 'GOROOT', 'GOMODCACHE']));
const built = objects(go(['version', '-m', '-json', ...binaries]));
if (built.length !== targets.length) throw new Error('Expected build information for all eight signer binaries');

const std = section(`Go standard library (${GOVERSION})`, resolve(GOROOT));
const vendor = join(std.root, 'src', 'vendor');
const vendored = [...readFileSync(join(vendor, 'modules.txt'), 'utf8').matchAll(/^# (\S+) v\S+/gm)]
  .map(([, path]) => join(vendor, path)).sort((a, b) => b.length - a.length);
const thirdParty = new Map();

for (const [index, [target, [os, arch]]] of targets.entries()) {
  const info = built[index];
  const settings = new Map(info.Settings?.map(({ Key, Value }) => [Key, Value]));
  if (info.GoVersion !== GOVERSION || settings.get('GOOS') !== os || settings.get('GOARCH') !== arch ||
      settings.get('CGO_ENABLED') !== '0' || (arch === 'arm' && !/^7(?:,hardfloat)?$/.test(settings.get('GOARM')))) {
    throw new Error(`Unexpected build settings for ${target}; use the Go toolchain that built the release`);
  }
  const linked = new Map((info.Deps ?? []).map(dep => [dep.Path, dep]));
  const pending = new Set(linked.keys());
  const archSetting = `GO${arch.toUpperCase()}`;
  const packages = objects(go([
    'list', '-mod=readonly', '-deps', '-json=ImportPath,Dir,Goroot,Module,EmbedFiles',
    `-tags=${settings.get('-tags') ?? ''}`, '.',
  ], {
    ...offline, GOOS: os, GOARCH: arch, CGO_ENABLED: '0',
    [archSetting]: settings.get(archSetting) ?? '',
    GOEXPERIMENT: settings.get('GOEXPERIMENT') ?? '',
    GOFIPS140: settings.get('GOFIPS140') ?? 'off',
  }));
  if (!packages.some(pkg => pkg.Module?.Main && pkg.Module.Path === info.Main?.Path && pkg.ImportPath === info.Path)) {
    throw new Error(`Signer source does not match the ${target} binary`);
  }

  for (const pkg of packages) {
    let part, licenseRoot;
    if (pkg.Goroot) {
      // A non-cgo build uses the Go stub, not the bundled BoringSSL object.
      if (pkg.ImportPath === 'crypto/internal/boring') continue;
      part = std;
      if (contains(vendor, pkg.Dir)) {
        licenseRoot = vendored.find(root => contains(root, pkg.Dir));
        if (!licenseRoot) throw new Error(`Unknown Go-vendored package: ${pkg.ImportPath}`);
      }
      if (pkg.ImportPath === 'time/tzdata') addFile(std, join(std.root, 'lib', 'time', 'README'));
    } else {
      const mod = pkg.Module;
      if (mod?.Main && mod.Path === info.Main.Path) continue;
      const dep = linked.get(mod?.Path);
      if (!dep || dep.Replace || mod.Replace || mod.Version !== dep.Version || !dep.Sum || mod.Sum !== dep.Sum ||
          !mod.Dir || !contains(GOMODCACHE, mod.Dir)) {
        throw new Error(`No matching cached module for ${target}: ${pkg.ImportPath}`);
      }
      pending.delete(mod.Path);
      const id = `${mod.Path}@${mod.Version}`;
      part = thirdParty.get(id);
      if (!part) {
        part = section(id, resolve(mod.Dir));
        thirdParty.set(id, part);
      }
    }
    collect(part, pkg.Dir, licenseRoot);
    for (const file of pkg.EmbedFiles ?? []) collect(part, dirname(join(pkg.Dir, file)), licenseRoot);
  }
  if (pending.size) throw new Error(`Missing source modules for ${target}: ${[...pending].sort().join(', ')}`);
}

const output = [
  'Vector MCP Signer third-party notices',
  `Native binaries:\n${targets.map(([target]) => `  ${target}`).join('\n')}`,
];
for (const part of [std, ...[...thirdParty.keys()].sort().map(id => thirdParty.get(id))]) {
  output.push(`${part.title}\n${'-'.repeat(part.title.length)}`);
  for (const name of [...part.files.keys()].sort()) output.push(`[${name}]\n${part.files.get(name)}`);
}
writeFileSync(join(import.meta.dirname, 'build', 'THIRD-PARTY-NOTICES.txt'), `${output.join('\n\n')}\n`);
