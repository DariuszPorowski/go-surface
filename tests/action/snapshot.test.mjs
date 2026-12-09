// Installing the native archive of a GoReleaser snapshot proves that archive
// names and layout match what the Action downloads, verifies and extracts.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import path from 'node:path';
import { test } from 'node:test';
import { nativeArtifact } from '../../scripts/action.mjs';
import { runAction, tempDir, writeModule } from './support.mjs';

const dist = process.env.GO_SURFACE_RELEASE_DIR;
// snapshot.version_template in .goreleaser.yml.
const version = 'v0.0.0-snapshot';

test('a snapshot archive installs and runs through the Action',
  { skip: !dist && 'needs GO_SURFACE_RELEASE_DIR; run task snapshot, then task release:check' }, async (t) => {
    const directory = String(dist);
    const { archive } = nativeArtifact();
    const listed = (await readFile(path.join(directory, 'checksums.txt'), 'utf8')).split(/\r?\n/)
      .map((line) => line.trim().split(/\s+/)[1]).filter((name) => name === archive);
    assert.equal(listed.length, 1, `checksums.txt must list ${archive} once`);
    const workspace = await tempDir(t);
    const [old, newer] = [path.join(workspace, 'old'), path.join(workspace, 'new')];
    await writeModule(old, 'const Value=1');
    await writeModule(newer, 'const Value=2');
    const { outputs, code, log } = await runAction(t,
      { asset: path.join(directory, archive), checksum: path.join(directory, 'checksums.txt') },
      { inputs: { TEST_RELEASE_TAG: version, INPUT_VERSION: version, 'INPUT_OLD-DIR': old, 'INPUT_NEW-DIR': newer,
        INPUT_OFFLINE: 'true', 'INPUT_FAIL-ON': 'never' } });
    assert.equal(code, 0, log);
    assert.deepEqual([outputs.version, outputs.status, outputs['api-change'], outputs['analysis-complete']],
      [version, 'complete', 'breaking', 'true'], log);
  });
