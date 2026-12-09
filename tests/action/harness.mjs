// Runs action/index.mjs as the action.yml step does: called from a script
// in the actions/github-script that action.yml pins, with the toolkit
// github-script passes, but against an in-process fake of the github.com API
// that serves the release fixture and a fake `gh attestation verify`. The tests
// drive it through TEST_* variables and a hooks module (TEST_HOOKS).
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { createReadStream, readFileSync } from 'node:fs';
import path from 'node:path';
import { Readable } from 'node:stream';
import { pathToFileURL } from 'node:url';
import run, { runProcess } from '../../action/index.mjs';

const { env } = process;
const tag = env.TEST_RELEASE_TAG || 'v9.9.9';
const commit = '1'.repeat(40);
const assetFiles = [String(env.TEST_ASSET), String(env.TEST_CHECKSUM), ...JSON.parse(env.TEST_EXTRA_ASSETS || '[]')];
let verified = false;

// The Action reports every error as a failed step, so a broken expectation
// is recorded here as well and turns into a distinct harness exit code.
const violations = [];
function expect(assertion) {
  try {
    assertion();
  } catch (error) {
    violations.push(error);
    throw error;
  }
}

const httpError = (status) => Object.assign(new Error(`HTTP ${status}`), { status });

function releaseMetadata() {
  const assets = assetFiles.map((file, index) => {
    const data = readFileSync(file);
    const digest = createHash('sha256').update(data).digest('hex');
    return { id: index + 1, name: path.basename(file), state: 'uploaded', size: data.length, digest: `sha256:${digest}` };
  });
  const release = { tag_name: tag, draft: false, prerelease: tag.includes('-'), assets };
  switch (env.TEST_RELEASE_MODE) {
    case 'missing': throw httpError(404);
    case 'unavailable': throw httpError(503);
    case 'malformed': return 'not release metadata';
    case 'draft': release.draft = true; break;
    case 'prerelease': release.prerelease = true; break;
    case 'prerelease-tag': release.tag_name = `${tag}-rc.1`; break;
    case 'wrong-tag': release.tag_name = 'v9.9.8'; break;
    case 'missing-asset': assets.pop(); break;
    case 'duplicate-asset': assets.push(assets[0]); break;
    case 'incomplete-asset': assets[0].state = 'open'; break;
    case 'size-mismatch': assets[0].size += 1; break;
    case 'digest-mismatch': assets[0].digest = `sha256:${'0'.repeat(64)}`; break;
  }
  return release;
}

/** The github-script `getOctokit`, serving the release fixture. */
function getOctokit(token, options) {
  expect(() => assert.equal(token, 'test-token'));
  expect(() => assert.deepEqual(options, { baseUrl: 'https://api.github.com' }));
  const endpoint = (handler) => async (parameters) => {
    expect(() => assert.deepEqual([parameters.owner, parameters.repo], ['DariuszPorowski', 'go-surface']));
    return { data: await handler(parameters) };
  };
  return {
    rest: {
      repos: {
        getLatestRelease: endpoint(() => releaseMetadata()),
        getReleaseByTag: endpoint((parameters) => {
          if (parameters.tag !== tag) throw httpError(404);
          return releaseMetadata();
        }),
        getReleaseAsset: endpoint((parameters) => {
          // Beyond the first archive and the checksums, assets are only published, never installed.
          expect(() => assert.ok(parameters.asset_id <= 2, `unselected asset ${assetFiles[parameters.asset_id - 1]} was downloaded`));
          expect(() => assert.equal(parameters.headers.accept, 'application/octet-stream'));
          expect(() => assert.equal(parameters.request.parseSuccessResponseBody, false));
          return Readable.toWeb(createReadStream(assetFiles[parameters.asset_id - 1]));
        }),
      },
      git: {
        getRef: endpoint((parameters) => {
          expect(() => assert.equal(parameters.ref, `tags/${tag}`));
          return { object: { type: env.TEST_TAG_TYPE || 'commit', sha: commit } };
        }),
        getTag: endpoint((parameters) => {
          expect(() => assert.equal(parameters.tag_sha, commit));
          return { object: { type: env.TEST_TAG_LOOP ? 'tag' : 'commit', sha: commit } };
        }),
      },
    },
  };
}

/** A fake `gh attestation verify` that only accepts the Action's exact policy. */
function verifyAttestation(args, options) {
  expect(() => assert.deepEqual(args, ['attestation', 'verify', args[2], '--repo', 'DariuszPorowski/go-surface',
    '--signer-workflow', 'DariuszPorowski/go-surface/.github/workflows/release.yml',
    '--source-ref', `refs/tags/${tag}`, '--source-digest', commit, '--deny-self-hosted-runners']));
  expect(() => assert.equal(path.basename(args[2]), path.basename(assetFiles[0])));
  expect(() => assert.deepEqual([options.env.GH_HOST, options.env.GH_TOKEN], ['github.com', 'test-token']));
  verified = env.TEST_VERIFY_FAIL !== '1';
  return { exitCode: verified ? 0 : 1, stdout: '', stderr: '' };
}

/** Commands may run only after verification, and never build from source. */
function expectReleaseCommand(command) {
  expect(() => assert.notEqual(path.basename(command, '.exe'), 'go', 'the Action must never build from source'));
  expect(() => assert.ok(verified, 'archives are verified before extraction or execution'));
}

/** Runs the analysis as a real command. */
function runAnalysis(command, args, options) {
  expectReleaseCommand(command);
  return runProcess(command, args, options);
}

/**
 * Runs the Action with the toolkit github-script passes.
 * @param {{ core: any, exec: any }} toolkit
 */
export default async function harness({ core, exec }) {
  /** The toolkit `exec`, with the fake verifier for gh. */
  const toolkitExec = {
    ...exec,
    async getExecOutput(commandLine, args = [], options = {}) {
      // The toolkit splits an unquoted command line at spaces.
      const [, command] = /^"([^"]+)"$/.exec(commandLine) ?? [];
      expect(() => assert.ok(command, `the executable must be quoted: ${commandLine}`));
      if (command !== 'gh') {
        expectReleaseCommand(command);
        return exec.getExecOutput(commandLine, args, options);
      }
      if (env.TEST_MISSING_VERIFIER === '1') return exec.getExecOutput('"go-surface-test-missing-gh"', args, options);
      const result = verifyAttestation(args, options);
      if (result.exitCode !== 0 && !options.ignoreReturnCode) throw new Error(`The process 'gh' failed with exit code ${result.exitCode}`);
      return result;
    },
  };

  /** The toolkit `core`, which must only ever mask the token input. */
  const toolkitCore = {
    ...core,
    setSecret(secret) {
      expect(() => assert.equal(secret, 'test-token'));
      core.setSecret(secret);
    },
  };

  const hooks = { exec: toolkitExec, runProcess: runAnalysis };
  const { default: configure } = await import(pathToFileURL(String(env.TEST_HOOKS)).href);
  configure(hooks);
  const { exec: hookedExec, ...dependencies } = hooks;
  process.exitCode = await run({ core: toolkitCore, exec: hookedExec, getOctokit }, dependencies);
  if (process.listenerCount('SIGINT') + process.listenerCount('SIGTERM') !== 0) {
    violations.push(new Error('the run left signal listeners behind'));
  }
  if (violations.length > 0) {
    for (const violation of violations) console.error(violation);
    process.exitCode = 99;
  }
}
