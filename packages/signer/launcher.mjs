#!/usr/bin/env node
// Installed as build/index.js. The native process owns stdio, including the
// one-time keygen output. Never evaluate a command or find a signer on PATH.
import { spawn } from 'node:child_process';
import { constants } from 'node:os';
import { resolve } from 'node:path';

const target = `${process.platform}-${process.arch}`;
const binary = resolve(import.meta.dirname, target, process.platform === 'win32' ? 'vector-mcp-signer.exe' : 'vector-mcp-signer');
// Continue the same UTC budget as the TypeScript signer, regardless of cwd.
process.env.VECTOR_SIGNER_AUDIT_LOG_PATH ||= resolve(import.meta.dirname, '../../..', 'vector-signer-audit-log.json');
const child = spawn(binary, process.argv.slice(2), { stdio: 'inherit', windowsHide: true });
for (const signal of ['SIGINT', 'SIGTERM', 'SIGHUP']) {
  process.on(signal, () => child.kill(signal));
}
child.once('error', (err) => {
  console.error(`vector-mcp-signer: cannot start the bundled binary for ${target} (${err.code}). Check the installation and executable permissions.`);
  process.exitCode = 1;
});
child.once('exit', (code, signal) => {
  process.exitCode = code ?? 128 + constants.signals[signal];
});
