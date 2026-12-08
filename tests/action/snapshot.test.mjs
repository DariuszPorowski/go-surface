// Installing the native archive of a GoReleaser snapshot proves that archive
// names and layout match what the Action downloads, verifies and extracts.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import path from 'node:path';
import { test } from 'node:test';
import { nativeArtifact } from '../../scripts/action.mjs';
import { runAction, tempDir, writeModule } from './support.mjs';

const dist = process.env.GO_SURFACE_RELEASE_DIR;

test('a snapshot archive installs and runs through the Action',
  { skip: !dist && 'needs GO_SURFACE_RELEASE_DIR; run task snapshot, then task release:check' }, async (t) => {
    const directory = String(dist);
    const placeholder = 'go-surface_0.0.0';
    const suffix = nativeArtifact('v0.0.0').archive.slice(placeholder.length);
    const archives = (await readFile(path.join(directory, 'checksums.txt'), 'utf8')).split(/\r?\n/)
      .map((line) => line.trim().split(/\s+/)[1]).filter((name) => name?.startsWith('go-surface_') && name.endsWith(suffix));
    assert.equal(archives.length, 1, `the snapshot must contain exactly one native archive, found ${archives}`);
    const version = `v${archives[0].slice('go-surface_'.length, -suffix.length)}`;
    const workspace = await tempDir(t);
    const [old, newer] = [path.join(workspace, 'old'), path.join(workspace, 'new')];
    await writeModule(old, 'const Value=1');
    await writeModule(newer, 'const Value=2');
    const { outputs, code, log } = await runAction(t,
      { asset: path.join(directory, archives[0]), checksum: path.join(directory, 'checksums.txt') },
      { inputs: { TEST_RELEASE_TAG: version, INPUT_VERSION: version, 'INPUT_OLD-DIR': old, 'INPUT_NEW-DIR': newer,
        INPUT_OFFLINE: 'true', 'INPUT_FAIL-ON': 'never' } });
    assert.equal(code, 0, log);
    assert.deepEqual([outputs.version, outputs.status, outputs['api-change'], outputs['analysis-complete']],
      [version, 'complete', 'breaking', 'true'], log);
  });
