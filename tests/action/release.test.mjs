// Installing gsfc: only the exact published release, verified by its checksum
// and build provenance, is ever installed, and only an install-only run keeps
// it, on PATH.
import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { readdir, readFile, stat } from 'node:fs/promises';
import path from 'node:path';
import { before, describe, test } from 'node:test';
import { promisify } from 'node:util';
import {
  archiveName, buildGsfc, cancelDuring, executable, fileDir, legacyArchiveName, release, replaceOutput, runAction, tempDir, writeModule,
} from './support.mjs';

const workspace = await fileDir();
/** @type {string} */
let binary;
/** @type {{ asset: string, checksum: string }} */
let fixture;
const sources = { 'INPUT_OLD-DIR': path.join(workspace, 'old'), 'INPUT_NEW-DIR': path.join(workspace, 'new'), INPUT_OFFLINE: 'true' };

before(async () => {
  binary = await buildGsfc(workspace);
  fixture = await release(workspace, binary);
  await writeModule(sources['INPUT_OLD-DIR'], 'const Value=1');
  await writeModule(sources['INPUT_NEW-DIR'], 'const Value=1');
});

/** @param {string} file */
const pathEntries = async (file) => (await readFile(file, 'utf8')).split(/\r?\n/).filter(Boolean);

describe('the exact published release is installed', () => {
  // The publisher host is fixed, whatever GH_HOST the job sets.
  for (const version of ['', 'latest', 'v9.9.9', '9.9.9', ' latest ']) {
    test(`for version ${JSON.stringify(version)}`, async (t) => {
      const { outputs, code, log } = await runAction(t, fixture,
        { inputs: { ...sources, INPUT_VERSION: version, GH_HOST: 'untrusted.invalid', TEST_TAG_TYPE: 'tag' } });
      assert.equal(code, 0, log);
      assert.deepEqual([outputs['semver-type'], outputs.version, outputs.revision], ['patch', 'v9.9.9', '1'.repeat(40)]);
    });
  }
});

describe('nothing else is installed', () => {
  /** @type {Record<string, string>[]} */
  const cases = [
    { TEST_VERIFY_FAIL: '1' },
    { TEST_RELEASE_MODE: 'missing' },
    { TEST_RELEASE_MODE: 'missing', INPUT_VERSION: 'v9.9.9' },
    { TEST_RELEASE_MODE: 'unavailable' },
    { TEST_RELEASE_MODE: 'malformed' },
    { TEST_RELEASE_MODE: 'prerelease' },
    { TEST_RELEASE_MODE: 'prerelease-tag' },
    { TEST_RELEASE_MODE: 'draft' },
    { TEST_RELEASE_MODE: 'wrong-tag', INPUT_VERSION: 'v9.9.9' },
    { TEST_RELEASE_MODE: 'missing-asset' },
    { TEST_RELEASE_MODE: 'duplicate-asset' },
    { TEST_RELEASE_MODE: 'incomplete-asset' },
    { TEST_RELEASE_MODE: 'size-mismatch' },
    { TEST_RELEASE_MODE: 'digest-mismatch' },
    { TEST_TAG_TYPE: 'tree' },
    { TEST_TAG_TYPE: 'tag', TEST_TAG_LOOP: '1' },
    { INPUT_VERSION: 'v9.9.10' },
  ];
  for (const inputs of cases) {
    test(`with ${JSON.stringify(inputs)}`, async (t) => {
      const { outputs, code, log } = await runAction(t, fixture, { inputs });
      assert.equal(code, 2, log);
      assert.ok(outputs['analysis-complete'] !== 'true' && !outputs['semver-type'] && !outputs.version, log);
    });
  }

  for (const [name, hook, message] of [
    ['a wrong binary version', [replaceOutput, '--version', 0, 'v0.0.1\n'], 'version disagrees'],
    ['a failed extraction', [replaceOutput, '-xf', 2, ''], 'tar exited with code 2'],
  ]) {
    test(`with ${name}`, async (t) => {
      const { outputs, code, log } = await runAction(t, fixture, { hook: /** @type {any} */ (hook) });
      assert.equal(code, 2, log);
      assert.deepEqual([outputs['analysis-complete'], outputs['api-change']], ['false', 'unknown']);
      assert.ok(log.includes(String(message)), log);
    });
  }

  for (const [name, checksums, reason] of [
    ['an empty checksums file', () => '', 'checksums.txt must list exactly one SHA-256 digest'],
    ['a corrupt checksum', (/** @type {string} */ archive) => `${'0'.repeat(64)}  ${archive}\n`, 'does not match its checksums.txt digest'],
    ['an ambiguous checksum', (/** @type {string} */ archive, /** @type {string} */ digest) => `${digest}  ${archive}\n${digest}  ${archive}\n`,
      'checksums.txt must list exactly one SHA-256 digest'],
  ]) {
    test(`with ${name}`, async (t) => {
      const corrupt = await release(await tempDir(t), binary, { checksums: /** @type {any} */ (checksums) });
      const { outputs, code, log } = await runAction(t, corrupt, { inputs: { ...sources, INPUT_VERSION: 'v9.9.9' } });
      assert.equal(code, 2, log);
      assert.ok(outputs['analysis-complete'] !== 'true' && !outputs.version, log);
      assert.ok(log.includes(String(reason)), log);
    });
  }
});

// Releases published before the rename name their archives go-surface_<version>_<os>_<arch>.
// The version-free name is preferred, and whichever archive is selected is the
// one whose checksum and provenance are checked; a failure never falls back to the other.
describe('the archive of a release is chosen by name', () => {
  /** @param {string} archive */
  const wrongDigest = (archive) => `${'0'.repeat(64)}  ${archive}\n`;

  for (const [name, archives, selected, other] of [
    ['only the legacy name', [legacyArchiveName], legacyArchiveName, archiveName],
    ['both names', [archiveName, legacyArchiveName], archiveName, legacyArchiveName],
  ]) {
    test(`installs the verified ${selected === archiveName ? 'version-free' : 'legacy'} archive of a release with ${name}`, async (t) => {
      const published = await release(await tempDir(t), binary, { archives: /** @type {string[]} */ (archives) });
      const { outputs, code, log } = await runAction(t, published, { inputs: sources });
      assert.equal(code, 0, log);
      assert.deepEqual([outputs.version, outputs.revision], ['v9.9.9', '1'.repeat(40)]);
      assert.ok(log.includes(`Downloading ${selected} from release v9.9.9`), log);
      assert.ok(log.includes(`Verifying the build provenance of ${selected} (`), log);
      assert.ok(!log.includes(String(other)), log);
    });
  }

  for (const [name, archives, selected, other, checksums, reason, inputs] of [
    ['an unverified archive with only the legacy name', [legacyArchiveName], legacyArchiveName, archiveName,
      undefined, 'gh attestation verify exited with code 1', { TEST_VERIFY_FAIL: '1' }],
    ['a corrupt checksum with only the legacy name', [legacyArchiveName], legacyArchiveName, archiveName,
      wrongDigest, 'does not match its checksums.txt digest', {}],
    ['checksums that list only the version-free name for a legacy archive', [legacyArchiveName], legacyArchiveName, archiveName,
      (/** @type {string} */ _, /** @type {string} */ digest) => `${digest}  ${archiveName}\n`,
      `checksums.txt must list exactly one SHA-256 digest for ${legacyArchiveName}`, {}],
    ['an unverified archive with both names', [archiveName, legacyArchiveName], archiveName, legacyArchiveName,
      undefined, 'gh attestation verify exited with code 1', { TEST_VERIFY_FAIL: '1' }],
    ['a corrupt checksum of the version-free archive beside a valid legacy checksum', [archiveName, legacyArchiveName], archiveName,
      legacyArchiveName, (/** @type {string} */ archive, /** @type {string} */ digest) =>
        archive === archiveName ? wrongDigest(archive) : `${digest}  ${archive}\n`,
      'does not match its checksums.txt digest', {}],
    ['checksums that list only the legacy name beside both archives', [archiveName, legacyArchiveName], archiveName, legacyArchiveName,
      (/** @type {string} */ archive, /** @type {string} */ digest) => (archive === archiveName ? '' : `${digest}  ${archive}\n`),
      `checksums.txt must list exactly one SHA-256 digest for ${archiveName}`, {}],
  ]) {
    test(`installs nothing with ${name}`, async (t) => {
      const published = await release(await tempDir(t), binary,
        { archives: /** @type {string[]} */ (archives), checksums: /** @type {any} */ (checksums) });
      const { outputs, code, log } = await runAction(t, published, { inputs: { ...sources, ...(/** @type {Record<string, string>} */ (inputs)) } });
      assert.equal(code, 2, log);
      assert.ok(outputs['analysis-complete'] !== 'true' && !outputs['semver-type'] && !outputs.version, log);
      assert.ok(log.includes(String(reason)), log);
      assert.ok(log.includes(`Downloading ${selected} from release v9.9.9`), log);
      assert.ok(!log.includes(String(other)), log);
    });
  }
});

// The toolkit exec cannot pass a cancellation on to its command, so the run
// stops before its next command, cleans up and publishes error outputs.
describe('a cancelled run stops, cleans up and reports', () => {
  for (const [during, installed] of [['--version', false], ['github request', true]]) {
    test(`during ${during}`, async (t) => {
      const runnerTemp = await tempDir(t);
      const { outputs, code, log } = await runAction(t, fixture,
        { inputs: { ...sources, RUNNER_TEMP: runnerTemp }, hook: [cancelDuring, during] });
      assert.equal(code, 130, log);
      assert.deepEqual([outputs.status, outputs['analysis-complete'], outputs['report-path']], ['error', 'false', undefined], log);
      assert.equal(outputs.version === 'v9.9.9', installed);
      assert.deepEqual(await readdir(runnerTemp), []);
      assert.match(log, /the analysis was cancelled/);
    });
  }
});

describe('install-only', () => {
  // Neither the missing base-ref and head-ref an analysis needs outside a
  // pull request nor a report schema the Action cannot consume matter.
  for (const [name, value, hook] of [['true', 'true'], ['TRUE', 'TRUE'], ['trimmed', ' True '],
    ['new-schema', 'true', [replaceOutput, '--report-schema-version', 0, '99\n']]]) {
    test(`adds the verified executable alone to PATH with ${name}`, async (t) => {
      const runnerTemp = await tempDir(t);
      const { outputs, code, log, files } = await runAction(t, fixture,
        { inputs: { 'INPUT_INSTALL-ONLY': String(value), RUNNER_TEMP: runnerTemp }, hook: /** @type {any} */ (hook) });
      assert.equal(code, 0, log);
      assert.deepEqual(outputs, { version: 'v9.9.9', revision: '1'.repeat(40) }, 'install-only published analysis outputs');
      const added = await pathEntries(files.path);
      assert.equal(added.length, 1, `PATH additions: ${added}`);
      assert.equal(path.dirname(added[0]), runnerTemp);
      assert.deepEqual(await readdir(runnerTemp), [path.basename(added[0])]);
      assert.deepEqual(await readdir(added[0]), [executable]);
      const { stdout } = await promisify(execFile)(path.join(added[0], executable), ['--version']);
      assert.match(stdout, /^v9\.9\.9 /);
    });
  }

  for (const [name, value, hook, message, inputs, wantCode] of [
    ['a non-boolean value', '1', undefined, 'Input does not meet YAML 1.2 "Core Schema" specification: install-only', {}, 2],
    ['an unverified archive', 'true', undefined, 'gh attestation verify exited with code 1', { TEST_VERIFY_FAIL: '1' }, 2],
    ['a wrong binary version', 'true', [replaceOutput, '--version', 0, 'v0.0.1\n'], 'version disagrees', {}, 2],
    ['a missing PATH file', 'true', undefined, 'Missing file at path', { GITHUB_PATH: 'missing' }, 2],
    ['an analysis instead', 'false', [replaceOutput, '--report-schema-version', 0, '99\n'], 'does not implement report schema 0', {}, 2],
    ['a cancellation', 'true', [cancelDuring, '--version'], 'the installation was cancelled', {}, 130],
  ]) {
    test(`fails without leaving gsfc on PATH or in RUNNER_TEMP with ${name}`, async (t) => {
      const runnerTemp = await tempDir(t);
      const missing = path.join(runnerTemp, '..', `missing-${path.basename(runnerTemp)}`);
      /** @type {Record<string, string>} */
      const extra = { ...(/** @type {Record<string, string>} */ (inputs)) };
      if (extra.GITHUB_PATH) extra.GITHUB_PATH = missing;
      const { outputs, code, log, files } = await runAction(t, fixture,
        { inputs: { 'INPUT_INSTALL-ONLY': String(value), RUNNER_TEMP: runnerTemp, ...extra }, hook: /** @type {any} */ (hook) });
      assert.equal(code, wantCode, log);
      assert.ok(log.includes(String(message)), log);
      if (value === 'true') assert.equal(outputs.status, undefined, 'install-only published analysis outputs');
      assert.deepEqual(await pathEntries(files.path), []);
      await assert.rejects(stat(missing), { code: 'ENOENT' });
      assert.deepEqual(await readdir(runnerTemp), []);
    });
  }
});
