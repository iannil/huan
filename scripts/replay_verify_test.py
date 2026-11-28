#!/usr/bin/env python3
"""Unit and end-to-end tests for replay-verify.py using a fake binary."""
import importlib.util
import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).with_name('replay-verify.py')
spec = importlib.util.spec_from_file_location('replay_verify', SCRIPT)
replay = importlib.util.module_from_spec(spec)
spec.loader.exec_module(replay)

# A stand-in for the real binary: copies content/*.txt into the -d dir, writing
# only files whose bytes changed, and prints the two summary lines. It reports
# FAILED when a source file contains the word "poison".
FAKE_BINARY = r'''#!/usr/bin/env python3
import sys
from pathlib import Path
args = sys.argv[1:]
site = Path(args[args.index('-s') + 1])
out = Path(args[args.index('-d') + 1])
first = not out.exists()
out.mkdir(parents=True, exist_ok=True)
written = skipped = 0
poison = False
for src in sorted((site / 'content').glob('*.txt')):
    data = src.read_bytes()
    poison = poison or b'poison' in data
    dst = out / src.name
    if dst.exists() and dst.read_bytes() == data:
        skipped += 1
    else:
        dst.write_bytes(data)
        written += 1
mode, reason = ('full', 'no_snapshot') if first else ('incremental', '-')
print(f'Snapshot: mode={mode} reason={reason} written={written} skipped={skipped} removed=0')
if '--verify' in args:
    if poison:
        print('Verify: FAILED')
        print('  different: bad.txt')
        sys.exit(1)
    print(f'Verify: OK ({written + skipped} files, 0 exempt)')
'''


def run(*args, cwd=None):
    subprocess.run(args, cwd=cwd, check=True, capture_output=True)


class ParseTest(unittest.TestCase):
    def test_incremental_ok(self):
        parsed = replay.parse_build_output(
            'x\nSnapshot: mode=incremental reason=- written=9 skipped=12311 removed=0\n'
            'Verify: OK (12320 files, 0 exempt)\n')
        self.assertEqual((parsed['mode'], parsed['written'], parsed['skipped'], parsed['verify'],
                          parsed['files']), ('incremental', 9, 12311, 'ok', 12320))
        self.assertTrue(replay.step_passed(parsed, 0))

    def test_failed_verify(self):
        parsed = replay.parse_build_output(
            'Snapshot: mode=incremental reason=- written=1 skipped=2 removed=0\nVerify: FAILED\n')
        self.assertEqual(parsed['verify'], 'failed')
        self.assertFalse(replay.step_passed(parsed, 1))

    def test_missing_verify_line_is_not_a_pass(self):
        parsed = replay.parse_build_output('Snapshot: mode=full reason=no_snapshot written=3 skipped=0 removed=0\n')
        self.assertIsNone(parsed['verify'])
        self.assertFalse(replay.step_passed(parsed, 0))

    def test_ok_with_nonzero_exit_is_not_a_pass(self):
        parsed = replay.parse_build_output('Verify: OK (1 files, 0 exempt)\n')
        self.assertFalse(replay.step_passed(parsed, 2))

    def test_disabled(self):
        parsed = replay.parse_build_output('Snapshot: disabled reason=theme_hooks\n')
        self.assertEqual((parsed['mode'], parsed['reason']), ('disabled', 'theme_hooks'))

    def test_build_command(self):
        command = replay.build_command('/b', '/s', '/o', '/p', ['/k1', '/k2'])
        self.assertEqual(command, ['/b', 'build', '-s', '/s', '-d', '/o', '--plugins', '/p', '--verify',
                                   '--known-instability', '/k1', '--known-instability', '/k2'])
        self.assertEqual(replay.build_command('/b', '/s', '/o', None, []),
                         ['/b', 'build', '-s', '/s', '-d', '/o', '--verify'])


class EndToEndTest(unittest.TestCase):
    def make_site(self, root, poison_last=False):
        site = root / 'site'
        (site / 'content').mkdir(parents=True)
        (site / 'docs').mkdir()
        run('git', 'init', '-q', cwd=site)
        run('git', 'config', 'user.email', 't@example.invalid', cwd=site)
        run('git', 'config', 'user.name', 't', cwd=site)
        for index in range(4):
            (site / 'content' / 'a.txt').write_text(f'a{index}')
            (site / 'content' / 'b.txt').write_text('stable')
            if poison_last and index == 3:
                (site / 'content' / 'a.txt').write_text('poison')
            run('git', 'add', '-A', cwd=site)
            run('git', 'commit', '-q', '-m', f'edit {index}', cwd=site)
            # A publish-only commit must be skipped by the replay.
            (site / 'docs' / 'out.txt').write_text(f'out{index}')
            run('git', 'add', '-A', cwd=site)
            run('git', 'commit', '-q', '-m', f'deploy {index}', cwd=site)
        return site

    def make_binary(self, root):
        binary = root / 'fake-binary'
        binary.write_text(FAKE_BINARY)
        binary.chmod(binary.stat().st_mode | stat.S_IXUSR)
        return binary

    def replay(self, root, site, binary, *extra):
        summary = root / 'summary.json'
        result = subprocess.run([sys.executable, '-I', str(SCRIPT), '--site', str(site), '--bin', str(binary),
                                 '--commits', '3', '--summary', str(summary), *extra],
                                text=True, capture_output=True, env={**os.environ, 'TMPDIR': str(root / 'tmp')})
        return result, (json.loads(summary.read_text()) if summary.exists() else None)

    def test_replays_source_commits_and_leaves_site_untouched(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / 'tmp').mkdir()
            site, binary = self.make_site(root), self.make_binary(root)
            head_before = subprocess.run(['git', '-C', str(site), 'rev-parse', 'HEAD'], text=True,
                                         capture_output=True).stdout
            result, summary = self.replay(root, site, binary)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            # 3 source commits + 1 no-change rebuild; publish-only commits skipped.
            self.assertEqual(summary['steps'], 4)
            self.assertEqual([r['subject'] for r in summary['records'][:3]], ['edit 1', 'edit 2', 'edit 3'])
            self.assertEqual(summary['records'][0]['mode'], 'full')
            self.assertEqual([r['mode'] for r in summary['records'][1:]], ['incremental'] * 3)
            self.assertEqual(summary['records'][1]['written_files'], ['a.txt'])
            self.assertTrue(summary['records'][3]['unchanged_rebuild'])
            self.assertEqual(summary['records'][3]['written_files'], [])
            self.assertEqual(summary['failed'], [])
            # The site repo is untouched: same HEAD, clean tree, no worktrees, no .huan.
            self.assertEqual(subprocess.run(['git', '-C', str(site), 'rev-parse', 'HEAD'], text=True,
                                            capture_output=True).stdout, head_before)
            self.assertEqual(subprocess.run(['git', '-C', str(site), 'status', '--porcelain'], text=True,
                                            capture_output=True).stdout, '')
            self.assertFalse((site / '.huan').exists())
            # The temp dir is removed on success.
            self.assertEqual(list((root / 'tmp').iterdir()), [])

    def test_failed_verify_fails_the_replay_and_keeps_logs(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / 'tmp').mkdir()
            site, binary = self.make_site(root, poison_last=True), self.make_binary(root)
            result, summary = self.replay(root, site, binary)
            self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
            self.assertEqual(len(summary['failed']), 2)  # the poisoned commit and its no-change rebuild
            self.assertIn('FAIL', result.stdout)
            kept = list((root / 'tmp').iterdir())
            self.assertEqual(len(kept), 1)
            self.assertTrue((kept[0] / 'logs').is_dir())


if __name__ == '__main__':
    unittest.main()
