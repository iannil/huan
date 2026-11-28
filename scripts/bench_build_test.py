"""Regression checks for retained benchmark evidence and exact allowances."""
import importlib.util
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

SCRIPT = Path(__file__).with_name('bench-build.py')
spec = importlib.util.spec_from_file_location('bench_build', SCRIPT)
bench = importlib.util.module_from_spec(spec)
spec.loader.exec_module(bench)


class BenchmarkArtifactsTest(unittest.TestCase):
    def test_known_instability_reads_nested_exact_paths(self):
        with tempfile.TemporaryDirectory() as directory:
            artifact = Path(directory) / 'known.json'
            artifact.write_text(json.dumps({'build': {'baseline_unstable': ['posts/a/index.html']}}))
            self.assertEqual(bench.load_known_instability([artifact]), {'posts/a/index.html'})

    def test_known_instability_rejects_patterns_and_parent_paths(self):
        for path in ['../outside', '/absolute', 'posts/*/index.html']:
            with self.subTest(path=path), tempfile.TemporaryDirectory() as directory:
                artifact = Path(directory) / 'known.json'
                artifact.write_text(json.dumps({'baseline_unstable': [path]}))
                with self.assertRaises(ValueError):
                    bench.load_known_instability([artifact])

    def test_round_manifests_and_exact_allowance(self):
        for mode in ['allowed', 'unexpected', 'missing']:
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                for name in ['baseline', 'candidate']:
                    binary = root / name
                    binary.write_text('#!' + sys.executable + '\n' +
                        'from pathlib import Path\nimport sys\n' +
                        'out=Path(sys.argv[sys.argv.index("-d")+1]);out.mkdir(exist_ok=True)\n' +
                        f'candidate={name == "candidate"!r}\n' +
                        f'mode={mode!r}\n' +
                        'if not (candidate and mode=="missing"):\n' +
                        ' (out/"collision.html").write_text("alternate" if candidate else "original")\n' +
                        '(out/"stable.html").write_text("changed" if candidate and mode=="unexpected" else "stable")\n')
                    binary.chmod(0o700)
                known = root / 'known.json'
                known.write_text(json.dumps({'baseline_unstable': ['collision.html']}))
                result = subprocess.run([sys.executable, str(SCRIPT), '--source', str(root),
                    '--baseline', str(root/'baseline'), '--candidate', str(root/'candidate'),
                    '--baseline-plugins', str(root), '--candidate-plugins', str(root),
                    '--rounds', '1', '--known-instability', str(known)], capture_output=True, text=True,
                    env={**__import__('os').environ, 'TMPDIR': str(root)})
                artifacts = next(root.glob('huan-build-bench-*'))
                report = json.loads((artifacts/'results.json').read_text())
                self.assertEqual(len(list(artifacts.glob('*-manifest.json'))), 4)
                self.assertEqual(report['known_baseline_unstable'], ['collision.html'])
                if mode == 'allowed':
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(report['unexpected_differences'], [])
                elif mode == 'unexpected':
                    self.assertNotEqual(result.returncode, 0)
                    self.assertEqual(report['unexpected_differences'], ['stable.html'])
                else:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertEqual(report['missing_or_extra_files'], ['collision.html'])


def completed(returncode=0, stdout='', stderr=''):
    return subprocess.CompletedProcess(args=[], returncode=returncode, stdout=stdout, stderr=stderr)


class FullFlagProbeTest(unittest.TestCase):
    def test_probe_detects_full_flag_once(self):
        help_text = '      --full               force a full build\n      --noCache   disable caches\n'
        with mock.patch.object(bench.subprocess, 'run', return_value=completed(stdout=help_text)) as run:
            self.assertTrue(bench.supports_full(Path('/bin/huan'), env={'HUAN_HOME': '/x'}))
        run.assert_called_once()
        self.assertEqual(run.call_args.args[0], ['/bin/huan', 'build', '--help'])
        self.assertEqual(run.call_args.kwargs['env'], {'HUAN_HOME': '/x'})

    def test_probe_rejects_help_without_full_flag(self):
        for help_text in ['      --noCache   disable caches\n', '      --fullscreen  other\n',
                          '      --full-rebuild  other\n', '      --no-full  other\n']:
            with self.subTest(help_text=help_text), \
                    mock.patch.object(bench.subprocess, 'run', return_value=completed(stdout=help_text)):
                self.assertFalse(bench.supports_full(Path('/bin/huan')))

    def test_probe_false_on_failure(self):
        with mock.patch.object(bench.subprocess, 'run', return_value=completed(1, stderr='--full unknown')):
            self.assertFalse(bench.supports_full(Path('/bin/huan')))
        for error in [OSError('missing'), subprocess.TimeoutExpired(['huan'], 60)]:
            with self.subTest(error=error), mock.patch.object(bench.subprocess, 'run', side_effect=error):
                self.assertFalse(bench.supports_full(Path('/bin/huan')))

    def test_build_command_appends_full_only_when_asked(self):
        base = ['/bin/huan', 'build', '-s', '/site', '-d', '/out', '--plugins', '/plugins', '--timings']
        args = (Path('/bin/huan'), Path('/site'), Path('/out'), Path('/plugins'))
        self.assertEqual(bench.build_command(*args, False), base)
        self.assertEqual(bench.build_command(*args, True), base + ['--full'])

    def test_summary_records_full_flag_per_binary(self):
        # A snapshot-aware fake lists --full in its help and logs every argv;
        # the other one fails the probe like a pre-snapshot binary would not.
        for incremental in [False, True]:
            with self.subTest(incremental=incremental), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                for name, aware in [('baseline', False), ('candidate', True)]:
                    binary = root / name
                    binary.write_text('#!' + sys.executable + '\n' +
                        'from pathlib import Path\nimport sys\n' +
                        f'aware={aware!r}\n' +
                        'if "--help" in sys.argv:\n' +
                        ' print("      --full   force a full build" if aware else "      --timings")\n' +
                        ' sys.exit(0)\n' +
                        f'Path({str(root / (name + ".argv"))!r}).open("a").write(" ".join(sys.argv[1:]) + "\\n")\n' +
                        'out=Path(sys.argv[sys.argv.index("-d")+1]);out.mkdir(exist_ok=True)\n' +
                        '(out/"stable.html").write_text("stable")\n')
                    binary.chmod(0o700)
                command = [sys.executable, str(SCRIPT), '--source', str(root),
                           '--baseline', str(root/'baseline'), '--candidate', str(root/'candidate'),
                           '--baseline-plugins', str(root), '--candidate-plugins', str(root), '--rounds', '1']
                if incremental:
                    command.append('--incremental')
                result = subprocess.run(command, capture_output=True, text=True,
                                        env={**__import__('os').environ, 'TMPDIR': str(root)})
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn(str(root / '.huan' / 'snapshots'), result.stdout)
                artifacts = next(root.glob('huan-build-bench-*'))
                report = json.loads((artifacts/'results.json').read_text())
                self.assertEqual(report['incremental'], incremental)
                self.assertEqual(report['full_flag_passed'], {'baseline': False, 'candidate': not incremental})
                candidate_runs = (root/'candidate.argv').read_text().splitlines()
                baseline_runs = (root/'baseline.argv').read_text().splitlines()
                self.assertEqual(len(candidate_runs), 2)
                self.assertTrue(all(run.endswith('--full') != incremental for run in candidate_runs))
                self.assertFalse(any('--full' in run for run in baseline_runs))


if __name__ == '__main__':
    unittest.main()
