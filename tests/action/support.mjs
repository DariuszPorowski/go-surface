// Fixtures for the Action tests: a gsfc release built from this repository,
// and runs of the action.yml step in their own process, in the
// actions/github-script that action.yml pins and with the inputs and files the
// runner gives that step. Hooks run inside that process; they are serialized,
// so they use only their parameters.
import assert from 'node:assert/strict';
import { execFile, spawn } from 'node:child_process';
import { createHash } from 'node:crypto';
import { chmod, copyFile, mkdir, mkdtemp, readdir, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { after } from 'node:test';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';
import { nativeArtifact } from '../../action/index.mjs';

const execFileAsync = promisify(execFile);

export const repository = fileURLToPath(new URL('../../', import.meta.url));
/** action.yml, which keeps to plain block YAML with two-space indentation. */
export const actionYml = (await readFile(path.join(repository, 'action.yml'), 'utf8')).replaceAll('\r\n', '\n');
const harness = new URL('harness.mjs', import.meta.url).href;
/** The executable name inside release archives and on PATH. */
export const executable = process.platform === 'win32' ? 'gsfc.exe' : 'gsfc';
/** The tar that extracts release archives; Windows' bsdtar also writes ZIP. */
const tar = process.platform === 'win32' ? path.join(String(process.env.SystemRoot), 'System32', 'tar.exe') : 'tar';
/** The variables of the runner that each Action run gets its own value of, if any. */
const RUN_VARIABLE = /^(?:GO_SURFACE_|INPUT_|TEST_|GITHUB_(?:ENV|EVENT_NAME|EVENT_PATH|OUTPUT|PATH|STATE|STEP_SUMMARY)$)/i;

/**
 * Creates a directory that is removed after the test.
 * @param {{ after: (fn: () => Promise<void>) => void }} t
 */
export async function tempDir(t) {
  const directory = await mkdtemp(path.join(tmpdir(), 'gsfc-test-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  return directory;
}

/**
 * Creates a directory that is removed after every test of the file. Call it
 * while the test file loads: inside a hook, `after` would only cover the hook.
 */
export async function fileDir() {
  const directory = await mkdtemp(path.join(tmpdir(), 'gsfc-test-'));
  after(() => rm(directory, { recursive: true, force: true }));
  return directory;
}

/**
 * Builds gsfc from this repository, reporting the given release version.
 * @param {string} directory
 * @param {string} [version]
 */
export async function buildGsfc(directory, version = 'v9.9.9') {
  const binary = path.join(directory, executable);
  await execFileAsync('go', ['build', '-mod=readonly', '-buildvcs=false', '-trimpath', '-ldflags', `-X main.version=${version}`,
    '-o', binary, './cmd/gsfc'], { cwd: repository, env: { ...process.env, GOTOOLCHAIN: 'local', CGO_ENABLED: '0', GOWORK: 'off' } });
  return binary;
}

/** The native release archive of this platform. */
export const archiveName = nativeArtifact().archive;
/** The name that releases published before the rename give it: the version leads, and the project is not abbreviated. */
export const legacyArchiveName = archiveName.replace(/^gsfc/, 'go-surface_9.9.9');

/**
 * Packs gsfc into each named release archive and lists their digests in
 * checksums.txt, unless other checksums are given. The first archive is the
 * one the Action must install; the others are only published beside it.
 * @param {string} directory
 * @param {string} binary
 * @param {{ archives?: string[], checksums?: (archive: string, digest: string) => string }} [options]
 * `checksums` returns the checksums.txt lines of one archive.
 * @returns {Promise<{ asset: string, checksum: string, extra: string[] }>}
 */
export async function release(directory, binary, { archives = [archiveName], checksums } = {}) {
  const { executable: name } = nativeArtifact();
  const staging = await mkdtemp(path.join(directory, 'staging-'));
  await copyFile(binary, path.join(staging, name));
  if (process.platform !== 'win32') await chmod(path.join(staging, name), 0o755);
  const published = await mkdtemp(path.join(directory, 'release-'));
  const assets = [];
  let lines = '';
  for (const archive of archives) {
    const asset = path.join(published, archive);
    await execFileAsync(tar, [process.platform === 'win32' ? '-acf' : '-czf', asset, '-C', staging, name],
      { env: { ...process.env, COPYFILE_DISABLE: '1' } });
    const digest = createHash('sha256').update(await readFile(asset)).digest('hex');
    lines += checksums ? checksums(archive, digest) : `${digest}  ${archive}\n`;
    assets.push(asset);
  }
  const checksum = path.join(published, 'checksums.txt');
  await writeFile(checksum, lines);
  const [asset, ...extra] = assets;
  return { asset, checksum, extra };
}

/**
 * The INPUT_<NAME> variables with which the github-script step gets the
 * action.yml default of every input, except expression defaults.
 * @returns {Record<string, string>}
 */
function actionDefaults() {
  const [, inputs = ''] = /\ninputs:\n([\s\S]*?)\noutputs:\n/.exec(actionYml) ?? [];
  /** @type {Record<string, string>} */
  const defaults = {};
  let name = '';
  for (const line of inputs.split('\n')) {
    name = /^ {2}([a-z][a-z-]*):$/.exec(line)?.[1] ?? name;
    const value = /^ {4}default: (.*)$/.exec(line)?.[1];
    if (value !== undefined && !value.startsWith('${{')) {
      defaults[`INPUT_${name.toUpperCase()}`] = value.startsWith('"') ? JSON.parse(value) : value;
    }
  }
  return defaults;
}

// Never execute a bundle left behind by a previous run in the shared temp directory.
const bundleDirectory = await fileDir();
/** @type {Promise<string> | undefined} */
let githubScriptBundle;

async function fetchGitHubScript() {
  const [, commit] = /^ {6}uses: actions\/github-script@([\da-f]{40}) /m.exec(actionYml) ?? [];
  assert.ok(commit, 'action.yml must pin actions/github-script to a commit');
  /** @param {string[]} args */
  const git = (...args) => execFileAsync('git', ['-C', bundleDirectory, ...args], { encoding: 'buffer', maxBuffer: 64 * 1024 * 1024 });
  // github-script is a SHA-1 repository, whatever init.defaultObjectFormat says.
  await git('init', '--quiet', '--object-format=sha1');
  await git('fetch', '--quiet', '--depth=1', 'https://github.com/actions/github-script.git', commit);
  const { stdout } = await git('cat-file', 'blob', `${commit}:dist/index.js`);
  const bundle = path.join(bundleDirectory, 'index.cjs');
  await writeFile(bundle, stdout, { flag: 'wx' });
  return bundle;
}

/**
 * Runs a script in its own process as the runner runs the action.yml step: in
 * the github-script that action.yml pins, which passes the script its toolkit.
 * github-script gets its inputs from the step's `with`, the workflow token and
 * no debug logging; `variables` adds to the runner variables of this process.
 * @param {string} cwd
 * @param {string} script
 * @param {Record<string, string>} variables
 * @returns {Promise<{ code: number | null, log: string }>}
 */
export async function runGitHubScript(cwd, script, variables) {
  const [, step = ''] = /^ {6}with:\n([\s\S]*)/m.exec(actionYml) ?? [];
  /** @type {Record<string, string>} */
  const env = {
    ...Object.fromEntries(Object.entries(process.env).filter(([name]) => !RUN_VARIABLE.test(name))),
    'INPUT_GITHUB-TOKEN': 'test-workflow-token',
    INPUT_DEBUG: 'false',
  };
  for (const [, name, value] of step.matchAll(/^ {8}([a-z][a-z-]*): (?!\|)(.*)$/gm)) env[`INPUT_${name.toUpperCase()}`] = value;
  Object.assign(env, variables, { INPUT_SCRIPT: script });
  const bundle = await (githubScriptBundle ??= fetchGitHubScript());
  return new Promise((resolve, reject) => {
    const child = spawn(process.execPath, [bundle], { cwd, env, stdio: ['ignore', 'pipe', 'pipe'] });
    let log = '';
    child.stdout.setEncoding('utf8').on('data', (chunk) => { log += chunk; });
    child.stderr.setEncoding('utf8').on('data', (chunk) => { log += chunk; });
    child.once('error', reject);
    child.once('close', (code) => resolve({ code, log }));
  });
}

/**
 * Reads the outputs a step wrote to its GITHUB_OUTPUT file.
 * @param {string} file
 */
export async function readOutputs(file) {
  const lines = (await readFile(file, 'utf8')).replaceAll('\r\n', '\n').split('\n');
  /** @type {Record<string, string>} */
  const values = {};
  for (let i = 0; i < lines.length; i++) {
    const heredoc = lines[i].indexOf('<<');
    if (heredoc > 0) {
      const name = lines[i].slice(0, heredoc);
      const delimiter = lines[i].slice(heredoc + 2);
      const start = i + 1;
      while (++i < lines.length && lines[i] !== delimiter);
      assert.ok(i < lines.length, 'unterminated output');
      values[name] = lines.slice(start, i).join('\n');
    } else if (lines[i].includes('=')) {
      const [name, ...value] = lines[i].split('=');
      values[name] = value.join('=');
    }
  }
  return values;
}

/**
 * @typedef {((hooks: any, modules: { fs: typeof import('node:fs/promises'), path: typeof import('node:path') }, ...parameters: any[]) => void)} Hook
 * @typedef {{ outputs: Record<string, string>, code: number | null, log: string, files: { output: string, summary: string, path: string } }} ActionResult
 */

/**
 * Runs the Action in its own process as the action.yml step runs it, from a
 * caller module that must never be built, with every input default as the
 * runner passes it. `inputs` sets inputs, TEST_* controls of the harness and
 * runner variables.
 * @param {import('node:test').TestContext} t
 * @param {{ asset: string, checksum: string, extra?: string[] }} fixture
 * @param {{ inputs?: Record<string, string>, hook?: Hook | [Hook, ...any[]] }} [options]
 * @returns {Promise<ActionResult>}
 */
export async function runAction(t, { asset, checksum, extra = [] }, { inputs = {}, hook } = {}) {
  const root = await tempDir(t);
  const caller = path.join(root, 'caller');
  await mkdir(caller);
  await writeFile(path.join(caller, 'go.mod'), 'this caller module must never be used to build the Action');
  const files = { output: path.join(root, 'outputs'), summary: path.join(root, 'summary'), path: path.join(root, 'path') };
  for (const file of Object.values(files)) await writeFile(file, '');
  const [fn, ...parameters] = Array.isArray(hook) ? hook : [hook ?? (() => {})];
  const hooks = path.join(root, 'hooks.mjs');
  await writeFile(hooks, `import fs from 'node:fs/promises';\nimport path from 'node:path';\nconst hook = ${fn};\n` +
    `export default (hooks) => hook(hooks, { fs, path }, ...${JSON.stringify(parameters)});\n`);
  const { code, log } = await runGitHubScript(caller,
    'const { default: harness } = await import(process.env.TEST_HARNESS);\nawait harness({ core, exec });\n', {
      ...actionDefaults(),
      RUNNER_TEMP: root,
      GITHUB_OUTPUT: files.output,
      GITHUB_STEP_SUMMARY: files.summary,
      GITHUB_PATH: files.path,
      INPUT_TOKEN: 'test-token',
      TEST_ASSET: asset,
      TEST_CHECKSUM: checksum,
      TEST_EXTRA_ASSETS: JSON.stringify(extra),
      TEST_HARNESS: harness,
      TEST_HOOKS: hooks,
      ...inputs,
    });
  // github-script also sets its own result output, which action.yml does not publish.
  const { result, ...outputs } = await readOutputs(files.output);
  return { outputs, code, log, files };
}

/**
 * Hashes the paths and contents of every file under the given roots.
 * @param {...string} roots
 */
export async function fingerprint(...roots) {
  const hash = createHash('sha256');
  for (const root of roots) {
    const entries = (await readdir(root, { recursive: true, withFileTypes: true }))
      .map((entry) => ({ entry, name: path.relative(root, path.join(entry.parentPath, entry.name)) }))
      .toSorted((a, b) => (a.name < b.name ? -1 : 1));
    for (const { entry, name } of entries) {
      hash.update(`${name}\0`);
      if (entry.isFile()) hash.update(await readFile(path.join(root, name)));
    }
  }
  return hash.digest('hex');
}

/**
 * Writes a module of one Go file on each side.
 * @param {string} root
 * @param {string} source Declarations of package api.
 */
export async function writeModule(root, source) {
  await mkdir(root, { recursive: true });
  await writeFile(path.join(root, 'go.mod'), 'module example.com/api\n\ngo 1.26.0\n');
  await writeFile(path.join(root, 'api.go'), `package api\n${source}\n`);
}

/**
 * Runs gsfc itself and returns its exit code and standard output.
 * @param {string} binary
 * @param {string[]} args
 */
export function runGsfc(binary, args) {
  return new Promise((resolve, reject) => {
    execFile(binary, args, { env: { ...process.env, GOTOOLCHAIN: 'local' }, maxBuffer: 64 * 1024 * 1024 }, (error, stdout) => {
      if (error && typeof error.code !== 'number') reject(error);
      else resolve({ code: error ? Number(error.code) : 0, stdout });
    });
  });
}

// Hooks. They receive the harness hooks, which they may replace: `exec` (the
// toolkit exec, with the fake verifier), `runProcess` (the analysis) and `fs`.

/** @type {Hook} Fakes the result of every exec command whose first argument is `arg`. */
export const replaceOutput = (hooks, _, arg, exitCode, stdout) => {
  const { exec } = hooks;
  hooks.exec = { ...exec, getExecOutput: async (command, args, options) =>
    (args[0] === arg ? { exitCode, stdout, stderr: '' } : exec.getExecOutput(command, args, options)) };
};

/**
 * @type {Hook} Cancels the step while exec runs the command with these leading
 * arguments. On POSIX the step receives a real SIGINT, which ends Node at once
 * unless the run listens for it; Windows cannot signal a process, so there the
 * hook only emits the event.
 */
export const cancelDuring = (hooks, _, leading) => {
  const { exec } = hooks;
  hooks.exec = { ...exec, async getExecOutput(command, args, options) {
    if (args.slice(0, 2).join(' ') === leading) {
      if (process.platform === 'win32') process.emit('SIGINT', 'SIGINT');
      else process.kill(process.pid, 'SIGINT');
    }
    return exec.getExecOutput(command, args, options);
  } };
};

/** @type {Hook} Requires every child but the verifier to get no credentials, runtime access or file commands. */
export const expectNoCredentials = (hooks) => {
  const names = ['GH_TOKEN', 'GITHUB_TOKEN', 'GH_ENTERPRISE_TOKEN', 'GITHUB_ENTERPRISE_TOKEN', 'INPUT_TOKEN', 'GO_SURFACE_INPUT_TOKEN',
    'ACTIONS_RUNTIME_TOKEN', 'ACTIONS_ID_TOKEN_REQUEST_TOKEN', 'ACTIONS_ID_TOKEN_REQUEST_URL', 'INPUT_GITHUB-TOKEN', 'GITHUB_ENV',
    'GITHUB_OUTPUT'];
  const check = (args, options) => {
    const leaked = options?.env ? names.filter((name) => name in options.env) : ['the whole environment'];
    if (leaked.length > 0) throw new Error(`credential or runtime access leaked into a child: ${leaked.join(', ')}`);
  };
  const { exec, runProcess } = hooks;
  hooks.exec = { ...exec, async getExecOutput(command, args, options) {
    if (command !== '"gh"') check(args, options);
    return exec.getExecOutput(command, args, options);
  } };
  hooks.runProcess = async (command, args, options) => {
    check(args, options);
    return runProcess(command, args, options);
  };
};

/** @type {Hook} Makes an analyzer that wrote a complete report exit with an error, like an older compatible one. */
export const misleadAnalyzer = (hooks) => {
  const { runProcess } = hooks;
  hooks.runProcess = async (command, args, options) => {
    const code = await runProcess(command, args, options);
    return args.includes('--request') && code < 2 ? 2 : code;
  };
};

/** @type {Hook} Fails every removal of a temporary file. */
export const failRemoval = (hooks, { fs }) => {
  hooks.fs = { ...fs, async rm() { throw new Error('removal failed'); } };
};

/** @type {Hook} Fails the allocation of the work directory. */
export const failTempAllocation = (hooks, { fs }) => {
  hooks.fs = { ...fs, async mkdtemp() { throw new Error('cannot allocate temp'); } };
};

/** @type {Hook} Fails every stat, such as that of the report. */
export const failReportAccess = (hooks, { fs }) => {
  hooks.fs = { ...fs, async stat() { throw Object.assign(new Error('report access denied'), { code: 'EACCES' }); } };
};
