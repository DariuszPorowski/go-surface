// The Action's analysis: it must publish what the CLI reports for the same
// inputs, keep credentials from the analysis and never certify a result it
// could not deliver.
import assert from 'node:assert/strict';
import { copyFile, mkdir, readdir, readFile, writeFile } from 'node:fs/promises';
import path from 'node:path';
import { before, describe, test } from 'node:test';
import {
  buildGsfc, expectNoCredentials, failRemoval, failReportAccess, failTempAllocation, fileDir, fingerprint, misleadAnalyzer,
  release, replaceOutput, repository, runAction, runGsfc, tempDir, writeModule,
} from './support.mjs';

const goos = { win32: 'windows' }[process.platform] ?? process.platform;
const goarch = { x64: 'amd64' }[process.arch] ?? process.arch;
const workspace = await fileDir();

/** @type {string} */
let binary;
/** @type {{ asset: string, checksum: string }} */
let fixture;
// Source paths that a shell would split or expand.
const old = path.join(workspace, 'old $(echo literal) Ä');
const newer = path.join(workspace, 'new space Ä');

before(async () => {
  binary = await buildGsfc(workspace);
  fixture = await release(workspace, binary);
  await writeModule(old, 'const Value=1');
  await writeModule(newer, 'const Value=2');
});

/** @param {string} file */
const readReport = async (file) => JSON.parse(await readFile(file, 'utf8'));

describe('the Action reports what the CLI reports', () => {
  /** @type {Record<string, [Record<string, string>, string[]]>} */
  const scopes = {
    module: [{}, []],
    package: [{ INPUT_SCOPE: 'package', INPUT_PACKAGES: '["."]' }, ['--scope', 'package', '--package', '.']],
    file: [{ INPUT_SCOPE: 'file', INPUT_FILES: '["api.go"]' }, ['--scope', 'file', '--file', 'api.go']],
    isolated: [{ INPUT_SCOPE: 'file', 'INPUT_FILE-MODE': 'isolated', 'INPUT_OLD-FILES': '["api.go"]', 'INPUT_NEW-FILES': '["api.go"]' },
      ['--scope', 'file', '--file-mode', 'isolated', '--old-file', 'api.go', '--new-file', 'api.go']],
    'context-policy': [{
      INPUT_CONTEXTS: JSON.stringify([{ goos, goarch, tags: ['go_surface_extra'], cgo: false }, { goos: 'linux', goarch: '386', tags: ['go_surface_extra'], cgo: false }]),
      'INPUT_FAIL-ON': 'never',
      'INPUT_PRINT-COMPATIBLE': 'false',
    }, ['--target', `${goos}/${goarch}`, '--target', 'linux/386', '--tags', 'go_surface_extra', '--fail-on', 'never']],
  };
  for (const [scope, [inputs, flags]] of Object.entries(scopes)) {
    test(`for ${scope} scope`, async (t) => {
      const wantCode = scope === 'context-policy' ? 0 : 1;
      const { outputs, code, log } = await runAction(t, fixture,
        { inputs: { 'INPUT_OLD-DIR': old, 'INPUT_NEW-DIR': newer, INPUT_OFFLINE: 'true', ...inputs } });
      assert.equal(code, wantCode, log);
      assert.equal(outputs.status, 'complete', log);
      assert.equal(outputs['api-change'], 'breaking');
      assert.equal(outputs['analysis-complete'], 'true');
      // Only a whole-module analysis certifies a version bump.
      assert.equal(outputs['semver-type'], scope === 'module' || scope === 'context-policy' ? 'major' : '');
      assert.deepEqual([outputs.version, outputs.revision], ['v9.9.9', '1'.repeat(40)]);
      const cli = await runGsfc(binary, ['--old-dir', old, '--new-dir', newer, '--offline', '--cgo=false', '--format', 'json', ...flags]);
      assert.equal(cli.code, wantCode);
      assert.deepEqual(await readReport(outputs['report-path']), JSON.parse(cli.stdout));
    });
  }
});

test('the Action publishes exactly the outputs action.yml declares', async (t) => {
  const { outputs, code, log } = await runAction(t, fixture, { inputs: { 'INPUT_OLD-DIR': old, 'INPUT_NEW-DIR': newer, INPUT_OFFLINE: 'true' } });
  assert.equal(code, 1, log);
  const text = (await readFile(path.join(repository, 'action.yml'), 'utf8')).replaceAll('\r\n', '\n');
  const [, declared] = /\noutputs:\n([\s\S]*?)\nruns:\n/.exec(text) ?? [];
  assert.deepEqual(Object.keys(outputs).toSorted(), [...declared.matchAll(/^ {2}([a-z][a-z-]*):$/gm)].map(([, name]) => name).toSorted());
});

test('a build context that cannot be analyzed makes the analysis incomplete, not an error', async (t) => {
  const workspace = await tempDir(t);
  const [partialOld, partialNew] = [path.join(workspace, 'old'), path.join(workspace, 'new')];
  await writeModule(partialOld, 'const Value = 1');
  await writeModule(partialNew, 'const Value = 1');
  await writeFile(path.join(partialNew, 'broken_windows.go'), 'package api\nconst Broken int = "not an int"\n');
  const { outputs, code, log } = await runAction(t, fixture, { inputs: { 'INPUT_OLD-DIR': partialOld, 'INPUT_NEW-DIR': partialNew,
    INPUT_OFFLINE: 'true', INPUT_TARGETS: '["linux/amd64","windows/amd64"]' } });
  assert.equal(code, 2, log);
  assert.deepEqual([outputs.status, outputs['api-change'], outputs['analysis-complete']], ['incomplete', 'unknown', 'false']);
  const report = await readReport(outputs['report-path']);
  assert.equal(report.status, 'incomplete');
  assert.ok(!report.diagnostics.some((/** @type {{ code: string }} */ d) => d.code === 'execution.failed'));
});

describe('usage and bootstrap failures never pass', () => {
  /** @type {Record<string, { inputs?: Record<string, string>, hook?: any, setup?: (dir: string) => Promise<Record<string, string>> }>} */
  const cases = {
    'source-rejected': { inputs: { INPUT_VERSION: 'source' } },
    'missing-token': { inputs: { INPUT_TOKEN: ' ' } },
    'temp-allocation-failure': { hook: failTempAllocation },
    'bad-selector': { inputs: { INPUT_FILES: 'not-json' } },
    'stale-report': {
      setup: async (dir) => {
        await copyFile(path.join(repository, 'testdata', 'cases', 'report-v0.json'), path.join(dir, 'report.json'));
        return { 'INPUT_REPORT-PATH': path.join(dir, 'report.json') };
      },
    },
    'missing-push-pair': { inputs: { GITHUB_EVENT_NAME: 'push' } },
    'missing-verifier': { inputs: { TEST_MISSING_VERIFIER: '1' } },
  };
  for (const [name, { inputs = {}, hook, setup }] of Object.entries(cases)) {
    test(name, async (t) => {
      const sources = name === 'bad-selector' || name === 'stale-report' ? { 'INPUT_OLD-DIR': old, 'INPUT_NEW-DIR': newer } : {};
      const extra = setup ? await setup(await tempDir(t)) : {};
      const { outputs, code, log } = await runAction(t, fixture, { inputs: { ...sources, ...inputs, ...extra }, hook });
      assert.equal(code, 2, log);
      assert.ok(!outputs['semver-type'] && outputs['analysis-complete'] !== 'true', log);
    });
  }
});

test('a report that cannot be checked is an error', async (t) => {
  const { outputs, code, log } = await runAction(t, fixture,
    { inputs: { 'INPUT_OLD-DIR': old, 'INPUT_NEW-DIR': newer, INPUT_OFFLINE: 'true' }, hook: failReportAccess });
  assert.equal(code, 2, log);
  assert.equal(outputs['analysis-complete'], 'false');
  assert.match(log, /report access denied/);
});

// Boolean inputs, for the request or the Action, are toolkit YAML 1.2
// booleans that are checked before anything is installed.
for (const name of ['offline', 'print-compatible']) {
  test(`a boolean ${name} must be true or false`, async (t) => {
    const { outputs, code, log } = await runAction(t, fixture,
      { inputs: { 'INPUT_OLD-DIR': old, 'INPUT_NEW-DIR': newer, [`INPUT_${name.toUpperCase()}`]: '1' } });
    assert.equal(code, 2, log);
    assert.ok(!outputs.version, log);
    assert.equal(outputs['analysis-complete'], 'false');
    assert.ok(log.includes(`Input does not meet YAML 1.2 "Core Schema" specification: ${name}`), log);
  });
}

// Mapped external replacement directories are analyzed inputs, so the Action
// must refuse a report path inside them, existing or fresh, without changing
// them, while an ordinary mapped run still completes.
test('a report path inside mapped replacement directories is refused', async (t) => {
  const root = await tempDir(t);
  const [mappedOld, mappedNew] = [path.join(root, 'old'), path.join(root, 'new')];
  const [externalOld, externalNew] = [path.join(root, 'external old'), path.join(root, 'external new')];
  for (const [side, dependency, value] of [[mappedOld, externalOld, '1'], [mappedNew, externalNew, '2']]) {
    await mkdir(side, { recursive: true });
    await writeFile(path.join(side, 'go.mod'), 'module example.com/api\n\ngo 1.26.0\nrequire example.com/dep v0.0.0\nreplace example.com/dep => ../dependency\n');
    await writeFile(path.join(side, 'api.go'), 'package api\nimport "example.com/dep"\nconst Value = dep.Value\n');
    await mkdir(dependency, { recursive: true });
    await writeFile(path.join(dependency, 'go.mod'), 'module example.com/dep\n\ngo 1.26.0\n');
    await writeFile(path.join(dependency, 'dep.go'), `package dep\nconst Value = ${value}\n`);
  }
  const mapping = JSON.stringify({ replacements: [{ old: '../dependency', new: '../dependency', oldDirectory: externalOld, newDirectory: externalNew }] });
  /** @param {Record<string, string>} [extra] */
  const inputs = (extra = {}) => ({ 'INPUT_OLD-DIR': mappedOld, 'INPUT_NEW-DIR': mappedNew, INPUT_OFFLINE: 'true', INPUT_MAPPING: mapping, ...extra });
  const before = await fingerprint(mappedOld, mappedNew, externalOld, externalNew);
  for (const [destination, refusal] of [[path.join(externalNew, 'dep.go'), 'report-path must be fresh'],
    [path.join(externalOld, 'fresh.json'), 'outside analyzed source'], [path.join(externalNew, 'fresh.json'), 'outside analyzed source']]) {
    const { outputs, code, log } = await runAction(t, fixture, { inputs: inputs({ 'INPUT_REPORT-PATH': destination }) });
    assert.equal(code, 2, log);
    assert.notEqual(outputs['analysis-complete'], 'true');
    assert.ok(log.includes(refusal), log);
  }
  assert.equal(await fingerprint(mappedOld, mappedNew, externalOld, externalNew), before, 'a report changed a mapped dependency');
  const { outputs, code, log } = await runAction(t, fixture, { inputs: inputs() });
  assert.equal(code, 1, log);
  assert.deepEqual([outputs['analysis-complete'], outputs['api-change']], ['true', 'breaking']);
});

test('an executable without the report schema the Action reads is refused', async (t) => {
  const { outputs, code, log } = await runAction(t, fixture,
    { inputs: { 'INPUT_OLD-DIR': old, 'INPUT_NEW-DIR': newer }, hook: [replaceOutput, '--report-schema-version', 0, 'old tool usage\n'] });
  assert.equal(code, 2, log);
  assert.notEqual(outputs['analysis-complete'], 'true');
  assert.match(log, /schema 0/);
});

test('no child gets credentials, Actions runtime access or file commands', async (t) => {
  /** @type {Record<string, string>} */
  const inputs = { 'INPUT_OLD-DIR': old, 'INPUT_NEW-DIR': newer };
  for (const name of ['GH_TOKEN', 'GITHUB_TOKEN', 'GH_ENTERPRISE_TOKEN', 'GITHUB_ENTERPRISE_TOKEN', 'ACTIONS_RUNTIME_TOKEN',
    'ACTIONS_ID_TOKEN_REQUEST_TOKEN', 'ACTIONS_ID_TOKEN_REQUEST_URL', 'INPUT_GITHUB-TOKEN', 'GO_SURFACE_INPUT_TOKEN', 'GITHUB_ENV']) {
    inputs[name] = 'test-verification-only';
  }
  const { outputs, code, log } = await runAction(t, fixture, { inputs, hook: expectNoCredentials });
  assert.equal(code, 1, log);
  assert.equal(outputs['analysis-complete'], 'true');
});

// A failure after the typed report: the outputs and the Action exit agree, and
// no true completion marker survives. An analyzer that exits with an error
// after a complete report also marks the saved report as failed.
describe('a failure after the analysis is published as an error', () => {
  for (const [name, hook, cause] of [['misleading-analyzer', misleadAnalyzer, 'execution.failed'], ['summary-publication', undefined, '']]) {
    test(name, async (t) => {
      const [reportDir, runnerTemp] = [await tempDir(t), await tempDir(t)];
      const reportPath = path.join(reportDir, 'report.json');
      /** @type {Record<string, string>} */
      const inputs = { 'INPUT_OLD-DIR': old, 'INPUT_NEW-DIR': newer, 'INPUT_REPORT-PATH': reportPath, RUNNER_TEMP: runnerTemp };
      if (name === 'summary-publication') inputs.GITHUB_STEP_SUMMARY = await tempDir(t);
      const { outputs, code, log } = await runAction(t, fixture, { inputs, hook });
      assert.equal(code, 2, log);
      assert.deepEqual([outputs.status, outputs['api-change'], outputs['semver-type'], outputs['analysis-complete']],
        ['error', 'unknown', '', 'false'], log);
      assert.deepEqual(await readdir(runnerTemp), []);
      if (!cause) return;
      const saved = await readReport(reportPath);
      assert.deepEqual([saved.status, saved.apiChange, saved.coverage.completeForSelection], ['error', 'unknown', false]);
      assert.ok(saved.summary.breaking > 0 && saved.modules.length > 0 && saved.modules[0].minimumApiBump === 'unknown');
      assert.ok(saved.diagnostics.some((/** @type {{ code: string }} */ d) => d.code === cause), JSON.stringify(saved.diagnostics));
    });
  }
});

test('a temporary file that cannot be removed only warns', async (t) => {
  const { outputs, code, log } = await runAction(t, fixture,
    { inputs: { 'INPUT_OLD-DIR': old, 'INPUT_NEW-DIR': newer, INPUT_OFFLINE: 'true' }, hook: failRemoval });
  assert.equal(code, 1, log);
  assert.deepEqual([outputs['analysis-complete'], outputs['api-change']], ['true', 'breaking']);
  assert.match(log, /::warning::go-surface: cannot remove .*removal failed/);
});
