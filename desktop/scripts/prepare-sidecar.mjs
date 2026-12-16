// Builds the Go sidecar into src-tauri/binaries with the host target
// suffix Tauri's externalBin expects (freetokens-<triple>).
import { execSync } from 'node:child_process';
import { mkdirSync } from 'node:fs';

const release = process.argv.includes('--release');
const triple = execSync('rustc -Vv')
  .toString()
  .match(/host: (.+)/)[1]
  .trim();
if (!/^[A-Za-z0-9_-]+$/.test(triple)) {
  throw new Error(`unexpected rustc host triple: ${triple}`);
}

mkdirSync('src-tauri/binaries', { recursive: true });
const out = `desktop/src-tauri/binaries/freetokens-${triple}`;
const flags = release ? '-trimpath -ldflags "-s -w" ' : '';
execSync(`go build ${flags}-o ${out} ./cmd/freetokens`, {
  cwd: '..',
  stdio: 'inherit',
  env: { ...process.env, CGO_ENABLED: '0' },
});
console.log(`sidecar ready: ${out}`);
