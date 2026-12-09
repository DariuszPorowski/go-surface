// @ts-check
/**
 * @file Entry point of the go-surface GitHub Action. The action.yml step runs
 * it through the pinned actions/github-script, which provides Node.js on every
 * runner platform together with the Actions toolkit it bundles: `core`,
 * `exec` and a retrying `getOctokit`.
 *
 * The Action installs the precompiled go-surface release built for the runner's
 * platform and verifies its checksum and build provenance. By default it then
 * runs the analysis and publishes the typed results; with install-only it adds
 * the verified executable to PATH for the job's later steps instead. Published
 * releases are the only installation source: nothing is built from source and
 * no other version is substituted.
 */

import { spawn } from 'node:child_process';
import { createHash } from 'node:crypto';
import nodeFs from 'node:fs/promises';
import { constants } from 'node:os';
import path from 'node:path';

// The canonical case: gh matches --signer-workflow against the attestation
// certificate case-sensitively.
const OWNER = 'DariuszPorowski';
const REPO = 'go-surface';
const BINARY = 'gsfc';
const REPOSITORY = `${OWNER}/${REPO}`;
const GITHUB_API_URL = 'https://api.github.com';
const RELEASE_WORKFLOW = `${REPOSITORY}/.github/workflows/release.yml`;
const CHECKSUMS_FILE = 'checksums.txt';
const REPORT_SCHEMA_VERSION = '0';
// The contract with the gsfc github commands; it must equal githubAdapter in
// internal/cmd/github.go.
const GITHUB_ADAPTER = '1';
const MAX_TAG_DEPTH = 5;

const EXIT_SUCCESS = 0;
const EXIT_POLICY_FAILURE = 1;
const EXIT_ERROR = 2;
const EXIT_CANCELLED = 130;
const ANALYZER_EXIT_CODES = new Set([EXIT_SUCCESS, EXIT_POLICY_FAILURE, EXIT_ERROR, EXIT_CANCELLED]);

/** Release operating systems and architectures by their Node.js names. */
const GOOS = new Map([['darwin', 'darwin'], ['linux', 'linux'], ['win32', 'windows']]);
const GOARCH = new Map([['arm64', 'arm64'], ['x64', 'amd64']]);

/** A SemVer 2.0.0 release tag with a `v` prefix and no build metadata. */
const RELEASE_TAG =
  /^v(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)(?:-(?:0|[1-9]\d*|\d*[A-Za-z-][\dA-Za-z-]*)(?:\.(?:0|[1-9]\d*|\d*[A-Za-z-][\dA-Za-z-]*))*)?$/;
const GIT_OBJECT_ID = /^(?:[\da-f]{40}|[\da-f]{64})$/;
const SHA256_HEX = /^[\da-f]{64}$/i;

/**
 * The Action inputs that `gsfc github request` normalizes into the analysis
 * request; it reads them as GO_SURFACE_INPUT_<NAME> variables. The script
 * itself uses the other inputs.
 */
export const REQUEST_INPUTS = ['base-ref', 'head-ref', 'mode', 'repo-path', 'old-root', 'new-root', 'old-dir', 'new-dir',
  'scope', 'modules', 'packages', 'files', 'file-mode', 'old-files', 'new-files', 'mapping', 'mapping-file', 'contexts',
  'contexts-file', 'targets', 'tags', 'fail-on'];
export const REQUEST_BOOLEAN_INPUTS = ['cgo', 'include-internal', 'offline', 'compare-imports'];

/**
 * Variables withheld from every child process: credentials, the Actions
 * runtime and OIDC token request access a JavaScript action step receives,
 * workflow file commands, and the step's inputs, both the Action's and
 * github-script's own. Children that write outputs receive the output file
 * explicitly, and `gsfc github request` receives the request inputs.
 */
const WITHHELD_VARIABLE =
  /^(?:(?:GH|GITHUB)(?:_ENTERPRISE)?_TOKEN|GITHUB_(?:ENV|OUTPUT|PATH|STATE|STEP_SUMMARY)|ACTIONS_\w+|(?:GO_SURFACE_)?INPUT_.*)$/i;

/**
 * The `@actions/core` subset that actions/github-script passes as `core`.
 * @typedef {object} Core
 * @property {(name: string) => string} getInput
 * @property {(name: string) => boolean} getBooleanInput
 * @property {(message: string) => void} info
 * @property {(message: string) => void} warning
 * @property {(message: string) => void} error
 * @property {(message: string) => void} setFailed
 * @property {(name: string, value: string) => void} setOutput
 * @property {(secret: string) => void} setSecret
 * @property {(directory: string) => void} addPath
 * @property {<T>(name: string, fn: () => Promise<T>) => Promise<T>} group
 */

/**
 * The `@actions/exec` subset that actions/github-script passes as `exec`.
 * @typedef {{ env: NodeJS.ProcessEnv, ignoreReturnCode: boolean }} ExecOptions
 * @typedef {{ exitCode: number, stdout: string, stderr: string }} ExecOutput
 * @typedef {object} Exec
 * @property {(commandLine: string, args: string[], options: ExecOptions) => Promise<ExecOutput>} getExecOutput
 */

/**
 * The Octokit REST endpoints used here, from the github-script `getOctokit`.
 * @typedef {(parameters: Record<string, unknown>) => Promise<{ data: any }>} Endpoint
 * @typedef {object} GitHub
 * @property {{
 *   repos: Record<'getLatestRelease' | 'getReleaseByTag' | 'getReleaseAsset', Endpoint>,
 *   git: Record<'getRef' | 'getTag', Endpoint>,
 * }} rest
 * @typedef {(token: string, options: { baseUrl: string }) => GitHub} GetOctokit
 */

/**
 * The github-script arguments the Action uses.
 * @typedef {{ core: Core, exec: Exec, getOctokit: GetOctokit }} Toolkit
 */

/**
 * @typedef {(command: string, args: string[], options: { env: NodeJS.ProcessEnv }) => Promise<number>} RunProcess
 * @typedef {typeof nodeFs} FileSystem
 * @typedef {{ fs: FileSystem, runProcess: RunProcess }} Dependencies
 * @typedef {{ version: string, assets: any[] }} Release
 */

/**
 * Parses the `version` input. Empty or `latest` selects the latest stable
 * release; anything else must name an exact release, with or without `v`.
 * @param {string} [value]
 * @returns {string} `latest` or a release tag.
 */
export function parseVersionInput(value = '') {
  const version = value.trim();
  if (version === '' || version.toLowerCase() === 'latest') return 'latest';
  const tag = version.startsWith('v') ? version : `v${version}`;
  if (!RELEASE_TAG.test(tag)) {
    throw new Error(`version must be "latest" or an exact release such as v0.1.0, not ${JSON.stringify(value)}`);
  }
  return tag;
}

/**
 * Reads the inputs of an analysis with the toolkit `core`, so invalid ones
 * fail before anything is installed. The request inputs become the
 * GO_SURFACE_INPUT_<NAME> variables that `gsfc github request` reads.
 * @param {Core} core
 */
function readAnalysisInputs(core) {
  /** @param {string} name */
  const variable = (name) => `GO_SURFACE_INPUT_${name.toUpperCase().replaceAll('-', '_')}`;
  /** @type {Record<string, string>} */
  const request = Object.fromEntries([
    ...REQUEST_INPUTS.map((name) => [variable(name), core.getInput(name)]),
    ...REQUEST_BOOLEAN_INPUTS.map((name) => [variable(name), String(core.getBooleanInput(name))]),
  ]);
  return { reportPath: core.getInput('report-path'), printCompatible: core.getBooleanInput('print-compatible'), request };
}

/** @typedef {ReturnType<typeof readAnalysisInputs>} AnalysisInputs */

/**
 * Names the go-surface executable for a Node.js platform.
 * @param {string} [platform]
 */
function executableName(platform = process.platform) {
  return platform === 'win32' ? `${BINARY}.exe` : BINARY;
}

/**
 * Names the release archive built for a Node.js platform and architecture,
 * following the GoReleaser archive template, and the executable inside it.
 * @param {string} [platform]
 * @param {string} [arch]
 * @returns {{ archive: string, executable: string }}
 */
export function nativeArtifact(platform = process.platform, arch = process.arch) {
  const goos = GOOS.get(platform);
  const goarch = GOARCH.get(arch);
  if (!goos || !goarch) throw new Error(`go-surface releases do not include ${platform}/${arch}`);
  return {
    archive: `${BINARY}_${goos}_${goarch}.${goos === 'windows' ? 'zip' : 'tar.gz'}`,
    executable: executableName(platform),
  };
}

/**
 * Returns the SHA-256 digest a GoReleaser checksums file lists for a file.
 * @param {string} checksums File content.
 * @param {string} fileName
 */
export function listedChecksum(checksums, fileName) {
  const digests = checksums
    .split(/\r?\n/)
    .map((line) => line.trim().split(/\s+/))
    .filter((fields) => fields.length === 2 && (fields[1] === fileName || fields[1] === `*${fileName}`))
    .map(([digest]) => digest);
  if (digests.length !== 1 || !SHA256_HEX.test(digests[0])) {
    throw new Error(`${CHECKSUMS_FILE} must list exactly one SHA-256 digest for ${fileName}`);
  }
  return digests[0].toLowerCase();
}

/**
 * Copies an environment without any variable matched by WITHHELD_VARIABLE.
 * @param {NodeJS.ProcessEnv} [environment]
 * @returns {NodeJS.ProcessEnv}
 */
export function childEnvironment(environment = process.env) {
  return Object.fromEntries(Object.entries(environment).filter(([name]) => !WITHHELD_VARIABLE.test(name)));
}

/**
 * Runs the analysis without a shell and resolves with its exit code; a signal
 * exit is reported as 128 plus the signal number. The runner cancels a job by
 * signalling only this step's process, so while the child runs SIGINT and
 * SIGTERM are passed on to let it stop and clean up, which the toolkit `exec`
 * cannot do because it does not expose its child process. On Windows the
 * console already delivers Ctrl+C to the child, and listening only keeps this
 * process alive until the child exits.
 * @type {RunProcess}
 */
export function runProcess(command, args, { env }) {
  return new Promise((resolve, reject) => {
    const child = spawn(command, args, { env, stdio: ['ignore', 'inherit', 'inherit'] });
    /** @param {NodeJS.Signals} signal */
    const forward = (signal) => {
      if (process.platform !== 'win32') child.kill(signal);
    };
    const stopForwarding = () => process.off('SIGINT', forward).off('SIGTERM', forward);
    process.on('SIGINT', forward).on('SIGTERM', forward);
    child.once('error', (error) => {
      stopForwarding();
      reject(new Error(`cannot run ${command}: ${error.message}`, { cause: error }));
    });
    child.once('close', (code, signal) => {
      stopForwarding();
      resolve(code ?? 128 + (signal ? constants.signals[signal] : 0));
    });
  });
}

/**
 * Runs a command that must exit successfully through the toolkit `exec`, which
 * logs the command line and its output, and returns its trimmed standard
 * output. `exec` parses its command line, so the executable is quoted and must
 * not contain a double quote itself.
 * @param {Exec} exec
 * @param {string} label Command description for error messages.
 * @param {string} command Executable path, or a name to look up on PATH.
 * @param {string[]} args
 * @param {NodeJS.ProcessEnv} env The complete child environment.
 */
export async function execChecked(exec, label, command, args, env) {
  if (command.includes('"')) throw new Error(`cannot run ${label}: ${command} contains a double quote`);
  let output;
  try {
    output = await exec.getExecOutput(`"${command}"`, args, { env, ignoreReturnCode: true });
  } catch (error) {
    throw new Error(`cannot run ${label}: ${messageOf(error)}`, { cause: error });
  }
  if (output.exitCode !== EXIT_SUCCESS) throw new Error(`${label} exited with code ${output.exitCode}`);
  return output.stdout.trim();
}

/** @param {string} name */
function requiredEnvironment(name) {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is not set; go-surface must run as a GitHub Actions step`);
  return value;
}

/** @param {unknown} error */
const messageOf = (error) => (error instanceof Error ? error.message : String(error));
/** @param {unknown} error */
const statusOf = (error) => (error instanceof Error && 'status' in error ? error.status : undefined);
/** @param {unknown} error */
const codeOf = (error) => (error instanceof Error && 'code' in error ? error.code : undefined);

/**
 * Reports whether a path exists without following a final symbolic link.
 * @param {FileSystem} fs
 * @param {string} target
 */
async function pathExists(fs, target) {
  try {
    await fs.lstat(target);
    return true;
  } catch (error) {
    if (codeOf(error) === 'ENOENT') return false;
    throw error;
  }
}

/**
 * Fetches the requested release and requires it to be published and, for
 * `latest`, stable. Resolving `latest` once pins every later check to the
 * exact release tag.
 * @param {GitHub} github
 * @param {string} requested `latest` or a release tag.
 * @returns {Promise<Release>}
 */
async function fetchRelease(github, requested) {
  const latest = requested === 'latest';
  let release;
  try {
    ({ data: release } = latest
      ? await github.rest.repos.getLatestRelease({ owner: OWNER, repo: REPO })
      : await github.rest.repos.getReleaseByTag({ owner: OWNER, repo: REPO, tag: requested }));
  } catch (error) {
    if (statusOf(error) === 404) {
      const reason = latest ? 'no stable go-surface release has been published' : `go-surface release ${requested} does not exist`;
      throw new Error(reason, { cause: error });
    }
    throw new Error(`cannot read go-surface release ${requested}: ${messageOf(error)}`, { cause: error });
  }
  const version = release?.tag_name;
  if (typeof version !== 'string' || !RELEASE_TAG.test(version) || release.draft) {
    throw new Error(`release metadata for ${requested} names no published release`);
  }
  if (latest ? release.prerelease || version.includes('-') : version !== requested) {
    throw new Error(latest ? `latest release ${version} is not a stable release` : `release metadata names ${version}, not ${requested}`);
  }
  return { version, assets: Array.isArray(release.assets) ? release.assets : [] };
}

/**
 * Returns the release's single, completely uploaded asset with this name.
 * @param {Release} release
 * @param {string} name
 */
function findAsset(release, name) {
  const matches = release.assets.filter((asset) => asset?.name === name);
  if (matches.length !== 1) throw new Error(`release ${release.version} has no unique ${name} asset; no installation fallback`);
  if (matches[0].state !== 'uploaded') throw new Error(`release asset ${name} is not completely uploaded`);
  return matches[0];
}

/**
 * Streams a release asset into a new file, checks it against the size and
 * digest GitHub publishes for it, and returns its SHA-256 digest.
 * @param {GitHub} github
 * @param {FileSystem} fs
 * @param {any} asset Release asset metadata.
 * @param {string} destination
 */
async function downloadAsset(github, fs, asset, destination) {
  const hash = createHash('sha256');
  let size = 0;
  /** @param {AsyncIterable<Uint8Array>} body */
  async function* measured(body) {
    for await (const chunk of body) {
      hash.update(chunk);
      size += chunk.byteLength;
      yield chunk;
    }
  }
  try {
    const { data } = await github.rest.repos.getReleaseAsset({
      owner: OWNER,
      repo: REPO,
      asset_id: asset.id,
      headers: { accept: 'application/octet-stream' },
      request: { parseSuccessResponseBody: false },
    });
    await fs.writeFile(destination, measured(data), { flag: 'wx' });
  } catch (error) {
    throw new Error(`cannot download ${asset.name}: ${messageOf(error)}`, { cause: error });
  }
  const digest = hash.digest('hex');
  if (size !== asset.size || (asset.digest && asset.digest !== `sha256:${digest}`)) {
    throw new Error(`downloaded ${asset.name} does not match the size and digest GitHub published for it`);
  }
  return digest;
}

/**
 * Resolves a release tag, following annotated tags, to its commit.
 * @param {GitHub} github
 * @param {string} tag
 */
async function resolveTagCommit(github, tag) {
  let target;
  try {
    ({ object: target } = (await github.rest.git.getRef({ owner: OWNER, repo: REPO, ref: `tags/${tag}` })).data);
    for (let depth = 0; target?.type === 'tag' && depth < MAX_TAG_DEPTH; depth++) {
      ({ object: target } = (await github.rest.git.getTag({ owner: OWNER, repo: REPO, tag_sha: target.sha })).data);
    }
  } catch (error) {
    throw new Error(`cannot resolve release tag ${tag}: ${messageOf(error)}`, { cause: error });
  }
  if (target?.type !== 'commit' || !GIT_OBJECT_ID.test(target.sha)) {
    throw new Error(`release tag ${tag} does not resolve to a commit`);
  }
  return /** @type {string} */ (target.sha);
}

/**
 * Verifies the archive's build provenance attestation: it must have been
 * built on a GitHub-hosted runner by this repository's release workflow from
 * the release tag and the commit that tag resolves to. The publisher host is
 * fixed, whatever GH_HOST the job sets.
 * @param {Exec} exec
 * @param {{ archive: string, version: string, revision: string, token: string }} release
 */
async function verifyProvenance(exec, { archive, version, revision, token }) {
  const args = ['attestation', 'verify', archive, '--repo', REPOSITORY, '--signer-workflow', RELEASE_WORKFLOW,
    '--source-ref', `refs/tags/${version}`, '--source-digest', revision, '--deny-self-hosted-runners'];
  const env = { ...childEnvironment(), GH_HOST: 'github.com', GH_TOKEN: token, GH_PROMPT_DISABLED: '1', GH_NO_UPDATE_NOTIFIER: '1' };
  await execChecked(exec, 'gh attestation verify', 'gh', args, env);
}

/**
 * Extracts one file from a release archive with the operating system's tar.
 * Windows' bundled bsdtar reads ZIP archives; a GNU tar that Git for Windows
 * may put first on PATH does not.
 * @param {Exec} exec
 * @param {string} archive
 * @param {string} name
 * @param {string} directory
 */
async function extractFile(exec, archive, name, directory) {
  const tar = process.platform === 'win32' ? path.join(requiredEnvironment('SystemRoot'), 'System32', 'tar.exe') : 'tar';
  await execChecked(exec, 'tar', tar, ['-xf', archive, '-C', directory, name], childEnvironment());
}

/** One execution of the Action, from installation to cleanup. */
class ActionRun {
  /** The step exit code; any value but 0 or 1 fails the step. */
  exitCode = EXIT_ERROR;
  /** @type {unknown} The failure that ended the run early. */
  failure;
  /**
   * @type {string | undefined} This run's directory under RUNNER_TEMP. It
   * holds the downloads, the request and the executable; an install-only run
   * keeps only the executable there and adds the directory to PATH.
   */
  work;
  /** The run installs gsfc for later steps instead of running an analysis. */
  installOnly = false;
  /** The install-only executable is on PATH, so its directory stays. */
  addedToPath = false;
  /** The runner has cancelled the step. */
  cancelled = false;
  /** @type {AnalysisInputs | undefined} */
  analysisInputs;
  /** The analysis outputs have been published. */
  published = false;
  /** The installed executable gets no credentials and never downloads a Go toolchain. */
  analysisEnvironment = { ...childEnvironment(), GOTOOLCHAIN: 'local' };

  /**
   * @param {Toolkit} toolkit
   * @param {Dependencies} dependencies
   */
  constructor({ core, exec, getOctokit }, { fs, runProcess: run }) {
    this.core = core;
    this.exec = exec;
    this.getOctokit = getOctokit;
    this.fs = fs;
    this.runProcess = run;
  }

  /** The installed executable. */
  get executable() {
    return path.join(String(this.work), executableName());
  }

  /**
   * Records the runner's cancellation. The toolkit `exec` cannot pass it on to
   * its command, and without a listener Node would exit at once, skipping
   * cleanup, so the run stops before its next command instead.
   */
  #recordCancellation = () => {
    this.cancelled = true;
  };

  /**
   * Stops the run once the runner has cancelled the step: before provenance
   * verification, after installation and before the analysis starts. The
   * analysis receives the signal itself, and its result is still published.
   */
  stopIfCancelled() {
    if (!this.cancelled) return;
    this.exitCode = EXIT_CANCELLED;
    throw new Error('cancelled by the runner');
  }

  /** @returns {Promise<number>} The step exit code. */
  async execute() {
    process.on('SIGINT', this.#recordCancellation).on('SIGTERM', this.#recordCancellation);
    try {
      this.installOnly = this.core.getBooleanInput('install-only');
      const token = this.core.getInput('token');
      if (!token) {
        throw new Error('the token input is empty; downloading and verifying releases needs a github.com token, which jobs outside github.com must pass explicitly');
      }
      this.core.setSecret(token);
      const requested = parseVersionInput(this.core.getInput('version'));
      if (!this.installOnly) this.analysisInputs = readAnalysisInputs(this.core);
      const github = this.getOctokit(token, { baseUrl: GITHUB_API_URL });
      this.work = await this.fs.mkdtemp(path.join(requiredEnvironment('RUNNER_TEMP'), `${REPO}-`));
      const { version, revision } = await this.core.group(`Install go-surface ${requested}`, () =>
        this.install(github, token, requested));
      this.stopIfCancelled();
      this.core.setOutput('version', version);
      this.core.setOutput('revision', revision);
      if (this.installOnly) this.addToPath();
      else await this.analyze();
    } catch (error) {
      this.failure = error;
      if (this.exitCode !== EXIT_CANCELLED) this.exitCode = EXIT_ERROR;
    } finally {
      await this.cleanUp();
      process.off('SIGINT', this.#recordCancellation).off('SIGTERM', this.#recordCancellation);
    }
    this.reportOutcome();
    return this.exitCode;
  }

  /**
   * Downloads the release's native archive, verifies its checksum and build
   * provenance, and extracts its executable into the work directory.
   * @param {GitHub} github
   * @param {string} token
   * @param {string} requested
   */
  async install(github, token, requested) {
    const work = String(this.work);
    const release = await fetchRelease(github, requested);
    const { version } = release;
    const artifact = nativeArtifact();
    const legacyArchive = `${REPO}_${version.slice(1)}${artifact.archive.slice(BINARY.length)}`;
     if (!release.assets.some((asset) => asset?.name === artifact.archive) &&
         release.assets.some((asset) => asset?.name === legacyArchive)) {
       artifact.archive = legacyArchive;
     }
    const archiveAsset = findAsset(release, artifact.archive);
    const checksumsAsset = findAsset(release, CHECKSUMS_FILE);
    this.core.info(`Downloading ${artifact.archive} from release ${version}`);
    const archive = path.join(work, artifact.archive);
    const checksums = path.join(work, CHECKSUMS_FILE);
    const digest = await downloadAsset(github, this.fs, archiveAsset, archive);
    await downloadAsset(github, this.fs, checksumsAsset, checksums);
    if (digest !== listedChecksum(await this.fs.readFile(checksums, 'utf8'), artifact.archive)) {
      throw new Error(`${artifact.archive} does not match its ${CHECKSUMS_FILE} digest`);
    }
    const revision = await resolveTagCommit(github, version);
    this.stopIfCancelled();
    this.core.info(`Verifying the build provenance of ${artifact.archive} (${revision})`);
    await verifyProvenance(this.exec, { archive, version, revision, token });
    await extractFile(this.exec, archive, artifact.executable, work);
    if (!(await this.fs.lstat(this.executable)).isFile()) {
      throw new Error(`${artifact.executable} in ${artifact.archive} is not a regular file`);
    }
    if (process.platform !== 'win32') await this.fs.chmod(this.executable, 0o700);
    await this.remove(archive, checksums);
    await this.checkExecutable(version);
    this.core.info(`Installed go-surface ${version}`);
    return { version, revision };
  }

  /**
   * Requires the installed executable to report the release version and, for
   * an analysis, the report schema this Action consumes. An install-only run
   * consumes no report, so its later steps may use any release.
   * @param {string} version
   */
  async checkExecutable(version) {
    const reported = await this.runTool(['--version']);
    if (reported !== version && !reported.startsWith(`${version} `)) {
      throw new Error(`installed executable reports ${JSON.stringify(reported)}; its version disagrees with release ${version}`);
    }
    if (this.installOnly) return;
    const schema = await this.runTool(['--report-schema-version']);
    if (schema !== REPORT_SCHEMA_VERSION) {
      throw new Error(`go-surface ${version} does not implement report schema ${REPORT_SCHEMA_VERSION}; no installation fallback`);
    }
  }

  /** Adds the work directory, which now holds only the executable, to PATH. */
  addToPath() {
    this.core.addPath(String(this.work));
    this.addedToPath = true;
    this.exitCode = EXIT_SUCCESS;
    this.core.info(`Added ${this.work} to PATH; later steps can run ${BINARY}`);
  }

  /** Runs the analysis and publishes its typed result as step outputs. */
  async analyze() {
    const inputs = /** @type {AnalysisInputs} */ (this.analysisInputs);
    const reportPath = inputs.reportPath || `${this.work}.json`;
    if (await pathExists(this.fs, reportPath)) throw new Error('report-path must be fresh; stale results are never reused');
    const request = path.join(String(this.work), 'request.json');
    await this.runTool(['github', 'request', '--adapter', GITHUB_ADAPTER, '--output', request],
      { ...this.analysisEnvironment, ...inputs.request });
    this.stopIfCancelled();
    const exitCode = await this.runProcess(this.executable,
      ['--request', request, '--format', 'json', '--output', reportPath], { env: this.analysisEnvironment });
    this.exitCode = ANALYZER_EXIT_CODES.has(exitCode) ? exitCode : EXIT_ERROR;
    const report = await this.fs.stat(reportPath).catch((error) => {
      if (codeOf(error) === 'ENOENT') return undefined;
      throw error;
    });
    if (!report?.isFile()) {
      if (this.exitCode !== EXIT_CANCELLED) this.exitCode = EXIT_ERROR;
      throw new Error('analysis produced no typed report; see the preceding error');
    }
    await this.runTool(['github', 'publish', '--adapter', GITHUB_ADAPTER, '--report', reportPath,
      '--exit-code', String(this.exitCode), '--output-file', requiredEnvironment('GITHUB_OUTPUT'),
      '--summary-file', requiredEnvironment('GITHUB_STEP_SUMMARY'), `--print-compatible=${inputs.printCompatible}`]);
    this.published = true;
  }

  /**
   * Runs the installed executable through the toolkit `exec`; it must exit
   * successfully.
   * @param {string[]} args
   * @param {NodeJS.ProcessEnv} [env] The complete child environment.
   * @returns {Promise<string>} The trimmed standard output.
   */
  runTool(args, env = this.analysisEnvironment) {
    return execChecked(this.exec, `${BINARY} ${args.slice(0, 2).join(' ')}`, this.executable, args, env);
  }

  /**
   * Removes temporary files. The runner empties RUNNER_TEMP after every job,
   * so a failed removal only warns.
   * @param {...string} targets
   */
  async remove(...targets) {
    for (const target of targets) {
      try {
        await this.fs.rm(target, { recursive: true, force: true });
      } catch (error) {
        this.core.warning(`go-surface: cannot remove ${target}: ${messageOf(error)}`);
      }
    }
  }

  /**
   * Removes the work directory unless it is on PATH. An analysis that failed
   * before publishing its outputs publishes error outputs instead.
   */
  async cleanUp() {
    if (this.work && !this.addedToPath) await this.remove(this.work);
    const failed = this.exitCode !== EXIT_SUCCESS && this.exitCode !== EXIT_POLICY_FAILURE;
    if (!this.installOnly && failed && !this.published) this.publishErrorOutputs();
  }

  /** Marks the outputs of a run that delivered no result. */
  publishErrorOutputs() {
    try {
      this.core.setOutput('status', 'error');
      this.core.setOutput('api-change', 'unknown');
      this.core.setOutput('semver-type', '');
      this.core.setOutput('analysis-complete', 'false');
    } catch (error) {
      this.core.error(`go-surface: ${messageOf(error)}`);
      this.exitCode = EXIT_ERROR;
    }
  }

  /** Fails the step with the most specific reason for a non-zero exit code. */
  reportOutcome() {
    switch (this.exitCode) {
      case EXIT_SUCCESS:
        return;
      case EXIT_POLICY_FAILURE:
        this.core.setFailed('go-surface: the API changes fail the fail-on policy; see the job summary');
        return;
      case EXIT_CANCELLED:
        this.core.setFailed(`go-surface: the ${this.installOnly ? 'installation' : 'analysis'} was cancelled`);
        return;
      default:
        this.core.setFailed(`go-surface: ${this.failure === undefined ? 'the analysis did not complete; see the errors above' : messageOf(this.failure)}`);
    }
  }
}

/**
 * Runs the Action. The action.yml step passes the github-script toolkit:
 * `core`, `exec` and `getOctokit`, whose clients inherit the step's retry
 * configuration.
 * @param {Toolkit} toolkit
 * @param {Partial<Dependencies>} [dependencies] Replacements for tests.
 * @returns {Promise<number>} 0 for success, 1 for a failed policy, 2 for an
 *   error or 130 for cancellation; every non-zero code fails the step.
 */
export default async function run({ core, exec, getOctokit }, dependencies = {}) {
  return new ActionRun({ core, exec, getOctokit }, { fs: nodeFs, runProcess, ...dependencies }).execute();
}
