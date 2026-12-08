import assert from 'node:assert/strict';
import { mkdir, readFile, writeFile } from 'node:fs/promises';
import path from 'node:path';
import test from 'node:test';
import { childEnvironment, execChecked, listedChecksum, nativeArtifact, parseVersionInput, REQUEST_BOOLEAN_INPUTS, REQUEST_INPUTS,
  runProcess } from '../../scripts/action.mjs';
import { actionYml, readOutputs, runGitHubScript, tempDir } from './support.mjs';

const repository = new URL('../../', import.meta.url);

const [, inputSection = ''] = /\ninputs:\n([\s\S]*?)\noutputs:\n/.exec(actionYml) ?? [];
const [, outputSection = ''] = /\noutputs:\n([\s\S]*?)\nruns:\n/.exec(actionYml) ?? [];
const [, runs = ''] = /\nruns:\n([\s\S]*)$/.exec(actionYml) ?? [];
/** @param {string} section */
const entryNames = (section) => [...section.matchAll(/^ {2}([a-z][a-z-]*):$/gm)].map(([, name]) => name);
const inputNames = entryNames(inputSection);
// The script is the last entry of action.yml, so it runs to the end of the
// file, blank lines included.
const [, scriptBlock = ''] = /^ {8}script: \|\n([\s\S]*)/m.exec(runs) ?? [];
const script = scriptBlock.replaceAll(/^ {10}/gm, '');

test('omitted, empty and latest versions select the latest stable release', () => {
  for (const value of [undefined, '', ' ', 'latest', ' latest ', 'LATEST']) {
    assert.equal(parseVersionInput(value), 'latest');
  }
});

test('exact versions normalize to strict SemVer release tags', () => {
  for (const value of ['1.2.3', 'v1.2.3', ' v1.2.3 ']) {
    assert.equal(parseVersionInput(value), 'v1.2.3');
  }
  for (const value of ['v1.2.3-rc.1', 'v0.0.0-snapshot', '10.20.30-alpha.beta-2']) {
    assert.equal(parseVersionInput(value), value.startsWith('v') ? value : `v${value}`);
  }
  for (const value of ['source', 'main', 'v1', 'v1.2', 'v01.2.3', 'v1.2.3-', 'v1.2.3-01', 'v1.2.3+build', '../v1.2.3',
    '$(echo v1.2.3)', 'v1.2.3;exit 0', 'v1.2.3\nother']) {
    assert.throws(() => parseVersionInput(value), /version must be "latest" or an exact release/);
  }
});

test('every action.yml input is read by the script or forwarded to gsfc github request, once', () => {
  const scriptInputs = ['version', 'token', 'install-only', 'report-path', 'print-compatible'];
  assert.deepEqual([...scriptInputs, ...REQUEST_INPUTS, ...REQUEST_BOOLEAN_INPUTS].toSorted(), inputNames.toSorted());
});

test('action.yml runs only the script, through a SHA-pinned github-script', () => {
  assert.match(runs, /^ {2}using: composite\n {2}steps:\n {4}- id: go-surface\n {6}uses: actions\/github-script@[\da-f]{40} # v\d+\.\d+\.\d+\n/);
  assert.equal([...runs.matchAll(/^ {4}- /gm)].length, 1, 'action.yml must have exactly one step');
  assert.doesNotMatch(runs, /^ +(?:run|shell):/m);
  for (const line of scriptBlock.split('\n')) assert.match(line, /^(?: {10}.*)?$/, 'the script must be the last entry of action.yml');
  assert.match(script, /await run\(/);
  assert.doesNotMatch(script, /\$\{\{/, 'github-script would evaluate an expression in the script as code');
});

test('action.yml passes every input to the script as data, as core.getInput reads it', () => {
  const [, block = ''] = /^ {6}env:\n([\s\S]*?)^ {6}with:\n/m.exec(runs) ?? [];
  const lines = block.split('\n').filter((line) => line.trim() !== '');
  for (const line of lines) assert.match(line, /^ {8}[^:\s]+: \S/, 'env must hold only variables');
  const environment = Object.fromEntries(lines.map((line) => /^ {8}([^:\s]+): (.*)$/.exec(line)?.slice(1) ?? []));
  assert.deepEqual(environment, {
    GO_SURFACE_ACTION_PATH: '${{ github.action_path }}',
    ...Object.fromEntries(inputNames.map((name) => [`INPUT_${name.toUpperCase()}`, '${{ inputs.' + name + ' }}'])),
  });
  // The runner sets github-script's own inputs over the step's environment.
  const githubScriptInputs = ['script', 'github-token', 'debug', 'user-agent', 'previews', 'result-encoding', 'retries',
    'retry-exempt-status-codes', 'base-url'];
  assert.deepEqual(inputNames.filter((name) => githubScriptInputs.includes(name)), []);
});

test('every action.yml output is the step output of the same name', () => {
  const values = [...outputSection.matchAll(/^ {2}([a-z][a-z-]*):\n {4}description: .+\n {4}value: (.+)$/gm)];
  assert.deepEqual(values.map(([, name, value]) => [name, value]),
    entryNames(outputSection).map((name) => [name, '${{ steps.go-surface.outputs.' + name + ' }}']));
});

test('the action.yml script runs scripts/action.mjs with the toolkit github-script passes', async (t) => {
  const actionPath = await tempDir(t);
  await mkdir(path.join(actionPath, 'scripts'));
  await writeFile(path.join(actionPath, 'scripts', 'action.mjs'), `export default async (toolkit) => {
  toolkit.core.setOutput('received', JSON.stringify({ names: Object.keys(toolkit), getInput: typeof toolkit.core.getInput,
    getExecOutput: typeof toolkit.exec?.getExecOutput, getOctokit: typeof toolkit.getOctokit }));
};
`);
  const output = path.join(actionPath, 'output');
  await writeFile(output, '');
  const { code, log } = await runGitHubScript(actionPath, script, { GO_SURFACE_ACTION_PATH: actionPath, GITHUB_OUTPUT: output });
  assert.equal(code, 0, log);
  assert.deepEqual(JSON.parse((await readOutputs(output)).received), { names: ['core', 'exec', 'getOctokit'],
    getInput: 'function', getExecOutput: 'function', getOctokit: 'function' });
});

test('every native platform has its release archive, matching .goreleaser.yml', async () => {
  const config = await readFile(new URL('.goreleaser.yml', repository), 'utf8');
  assert.match(config, /^project_name: go-surface\r?$/m);
  assert.match(config, /^    main: \.\/cmd\/gsfc\r?$/m);
  assert.match(config, /^    binary: gsfc\r?$/m);
  const operatingSystems = config.match(/^    goos: \[([^\]]+)\]\r?$/m);
  const architectures = config.match(/^    goarch: \[([^\]]+)\]\r?$/m);
  assert.ok(operatingSystems, 'GoReleaser must declare the supported operating systems');
  assert.ok(architectures, 'GoReleaser must declare the supported architectures');
  const targets = operatingSystems[1].split(',').flatMap((goos) =>
    architectures[1].split(',').map((goarch) => `${goos.trim()}_${goarch.trim()}`));
  const expected = [];
  for (const [platform, goos] of [['linux', 'linux'], ['darwin', 'darwin'], ['win32', 'windows']]) {
    for (const [arch, goarch] of [['x64', 'amd64'], ['arm64', 'arm64']]) {
      expected.push(`${goos}_${goarch}`);
      assert.deepEqual(nativeArtifact('v1.2.3', platform, arch), {
        archive: `go-surface_1.2.3_${goos}_${goarch}.${platform === 'win32' ? 'zip' : 'tar.gz'}`,
        executable: platform === 'win32' ? 'gsfc.exe' : 'gsfc',
      });
    }
  }
  assert.deepEqual(targets.toSorted(), expected.toSorted());
});

test('other platforms fail instead of selecting a foreign executable', () => {
  for (const [platform, arch] of [['freebsd', 'x64'], ['linux', 'ia32'], ['linux', 'arm'], ['win32', 'ppc64'], ['constructor', 'x64']]) {
    assert.throws(() => nativeArtifact('v1.2.3', platform, arch), /releases do not include/);
  }
});

test('checksums must list exactly one SHA-256 digest for the archive', () => {
  const digest = 'a'.repeat(64);
  const archive = 'go-surface_1.2.3_linux_amd64.tar.gz';
  assert.equal(listedChecksum(`${'b'.repeat(64)}  other.zip\n${digest}  ${archive}\n`, archive), digest);
  assert.equal(listedChecksum(`${digest.toUpperCase()} *${archive}\r\n`, archive), digest);
  for (const checksums of ['', `${digest}  ${archive}.sig\n`, `${digest}  ${archive}\n${digest}  ${archive}\n`,
    `${'z'.repeat(64)}  ${archive}\n`, `${digest.slice(1)}  ${archive}\n`, `${digest}  ${archive} extra\n`]) {
    assert.throws(() => listedChecksum(checksums, archive), /must list exactly one SHA-256 digest/);
  }
});

test('child processes never receive credentials, runtime access, file commands or step inputs', () => {
  const withheld = ['GH_TOKEN', 'gh_token', 'GITHUB_TOKEN', 'GH_ENTERPRISE_TOKEN', 'GITHUB_ENTERPRISE_TOKEN',
    'ACTIONS_RUNTIME_TOKEN', 'ACTIONS_ID_TOKEN_REQUEST_TOKEN', 'ACTIONS_ID_TOKEN_REQUEST_URL', 'ACTIONS_CACHE_URL',
    'ACTIONS_RESULTS_URL', 'INPUT_TOKEN', 'INPUT_BASE-REF', 'INPUT_GITHUB-TOKEN', 'INPUT_SCRIPT', 'GO_SURFACE_INPUT_TOKEN',
    'GO_SURFACE_INPUT_BASE_REF', 'GITHUB_ENV', 'GITHUB_PATH', 'GITHUB_STATE', 'GITHUB_OUTPUT', 'GITHUB_STEP_SUMMARY'];
  const kept = ['PATH', 'HOME', 'GOFLAGS', 'GOPRIVATE', 'GITHUB_EVENT_NAME', 'GITHUB_EVENT_PATH', 'GITHUB_WORKSPACE',
    'GO_SURFACE_ACTION_PATH', 'RUNNER_TEMP', 'GH_HOST'];
  const environment = Object.fromEntries([...withheld, ...kept].map((name) => [name, 'value']));
  assert.deepEqual(Object.keys(childEnvironment(environment)), kept);
});

test('runProcess reports exit codes without a shell', async () => {
  const script = 'process.exit(process.argv[1] === "$HOME" ? 3 : 4)';
  assert.equal(await runProcess(process.execPath, ['-e', script, '$HOME'], { env: process.env }), 3);
  await assert.rejects(runProcess('go-surface-test-missing-command', [], { env: process.env }),
    /cannot run go-surface-test-missing-command/);
  assert.equal(process.listenerCount('SIGINT'), 0);
});

test('execChecked quotes the executable for the toolkit exec and requires success', async () => {
  const calls = [];
  const exec = {
    async getExecOutput(commandLine, args, options) {
      calls.push([commandLine, args, options]);
      return { exitCode: args[0] === 'fail' ? 3 : 0, stdout: ' v1.2.3 \n', stderr: '' };
    },
  };
  const env = { PATH: 'bin' };
  assert.equal(await execChecked(exec, 'tool', '/opt/tool dir/tool', ['--version'], env), 'v1.2.3');
  assert.deepEqual(calls, [['"/opt/tool dir/tool"', ['--version'], { env, ignoreReturnCode: true }]]);
  await assert.rejects(execChecked(exec, 'tool', 'tool', ['fail'], env), /^Error: tool exited with code 3$/);
  await assert.rejects(execChecked(exec, 'tool', '/opt/a" "b', [], env), /cannot run tool: \/opt\/a" "b contains a double quote/);
  assert.equal(calls.length, 2);
  const missing = { getExecOutput: async () => { throw new Error('Unable to locate executable file: tool'); } };
  await assert.rejects(execChecked(missing, 'tool', 'tool', [], env), /cannot run tool: Unable to locate executable file: tool/);
});

test('runProcess forwards runner cancellation to the child', { skip: process.platform === 'win32' && 'Windows delivers Ctrl+C to the console' }, async () => {
  for (const [signal, exitCode] of [['SIGINT', 130], ['SIGTERM', 143]]) {
    const running = runProcess(process.execPath, ['-e', 'setInterval(() => {}, 1000)'], { env: process.env });
    await new Promise((resolve) => setTimeout(resolve, 500));
    process.emit(signal, signal);
    assert.equal(await running, exitCode);
    assert.equal(process.listenerCount(signal), 0);
  }
});

