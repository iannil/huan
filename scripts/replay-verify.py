#!/usr/bin/env python3
"""Replay a site's recent commits through incremental builds and verify each one.

For every replayed commit the site is checked out into a throw-away clone and
built with `build --verify`, which compares the incremental result with a clean
full build of the same source. The site repository itself is never modified:
the clone lives in a temp dir (git clone --shared --no-checkout) and the
publish dir is redirected outside the clone with -d.
"""
import argparse
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import time

SNAPSHOT_RE = re.compile(
    r'^Snapshot: mode=(?P<mode>\S+) reason=(?P<reason>\S+) '
    r'written=(?P<written>\d+) skipped=(?P<skipped>\d+) removed=(?P<removed>\d+)\s*$',
    re.M)
DISABLED_RE = re.compile(r'^Snapshot: disabled reason=(?P<reason>\S+)\s*$', re.M)
VERIFY_OK_RE = re.compile(r'^Verify: OK \((?P<files>\d+) files, (?P<exempt>\d+) exempt\)\s*$', re.M)
VERIFY_FAILED_RE = re.compile(r'^Verify: FAILED\s*$', re.M)


def parse_build_output(stdout):
    """Extract the snapshot summary and the verify verdict from build stdout."""
    result = dict(mode=None, reason=None, written=None, skipped=None, removed=None,
                  verify=None, files=None, exempt=None)
    match = SNAPSHOT_RE.search(stdout)
    if match:
        result.update(mode=match['mode'], reason=match['reason'],
                      written=int(match['written']), skipped=int(match['skipped']),
                      removed=int(match['removed']))
    else:
        match = DISABLED_RE.search(stdout)
        if match:
            result.update(mode='disabled', reason=match['reason'])
    match = VERIFY_OK_RE.search(stdout)
    if match:
        result.update(verify='ok', files=int(match['files']), exempt=int(match['exempt']))
    elif VERIFY_FAILED_RE.search(stdout):
        result['verify'] = 'failed'
    return result


def step_passed(parsed, returncode):
    """A step passes only when the build succeeded and verify printed OK."""
    return returncode == 0 and parsed['verify'] == 'ok'


def build_command(binary, site, out, plugins, known_instability, verify=True):
    command = [str(binary), 'build', '-s', str(site), '-d', str(out)]
    if plugins:
        command += ['--plugins', str(plugins)]
    if verify:
        command.append('--verify')
        for path in known_instability:
            command += ['--known-instability', str(path)]
    return command


def files_written_since(root, start_ns, limit):
    """List output files whose mtime is at or after start_ns (newest writes)."""
    written = []
    for directory, _, names in os.walk(root):
        for name in names:
            path = Path(directory) / name
            try:
                if path.lstat().st_mtime_ns >= start_ns:
                    written.append(path.relative_to(root).as_posix())
            except OSError:
                continue
    written.sort()
    return written[:limit], len(written)


def git(repo, *args):
    return subprocess.run(['git', '-C', str(repo), *args], check=True, text=True,
                          capture_output=True).stdout


def source_commits(repo, count, publish_dir):
    """Newest `count` commits that touch anything outside the publish dir, oldest first."""
    log = git(repo, 'log', f'-{count}', '--format=%H', '--', '.', f':(exclude){publish_dir}')
    return list(reversed(log.split()))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--site', type=Path, required=True, help='site git repository (read only)')
    parser.add_argument('--bin', type=Path, required=True, help='huan binary under test')
    parser.add_argument('--plugins', type=Path, help='plugins directory built from the same tree as --bin')
    parser.add_argument('--commits', type=int, default=10, help='how many recent source commits to replay')
    parser.add_argument('--publish-dir', default='docs',
                        help='publish dir inside the site repo; commits touching only it are skipped')
    parser.add_argument('--known-instability', type=Path, action='append', default=[])
    parser.add_argument('--show-written', type=int, default=20,
                        help='list up to N files written by each incremental step')
    parser.add_argument('--keep', action='store_true', help='keep the temp dir (clone, output, logs)')
    parser.add_argument('--summary', type=Path, help='also write the JSON summary to this path')
    args = parser.parse_args()

    site = args.site.resolve()
    binary = args.bin.resolve()
    commits = source_commits(site, args.commits, args.publish_dir)
    if len(commits) < 2:
        print('need at least 2 source commits to replay', file=sys.stderr)
        return 2

    root = Path(tempfile.mkdtemp(prefix='huan-replay-'))
    clone, out, logs = root / 'site', root / 'out', root / 'logs'
    logs.mkdir()
    env = dict(os.environ)
    env.setdefault('HUAN_HOME', str(root / 'huan-home'))
    print(f'replaying {len(commits)} commits of {site} in {root}')
    print(f'load1 at start: {os.getloadavg()[0]:.2f}')

    records, failed = [], False
    try:
        subprocess.run(['git', 'clone', '--quiet', '--shared', '--no-checkout', str(site), str(clone)],
                       check=True)
        # One extra step at the end rebuilds the last commit unchanged, to show
        # which files are rewritten even when no source changed.
        steps = [(sha, False) for sha in commits] + [(commits[-1], True)]
        for index, (sha, unchanged) in enumerate(steps):
            if not unchanged:
                git(clone, 'checkout', '--quiet', '--detach', '--force', sha)
            subject = git(clone, 'log', '-1', '--format=%s', sha).strip()
            command = build_command(binary, clone, out, args.plugins, args.known_instability)
            start_ns = time.time_ns()
            started = time.perf_counter()
            result = subprocess.run(command, text=True, capture_output=True, env=env)
            seconds = time.perf_counter() - started
            (logs / f'{index:02d}-{sha[:10]}.stdout').write_text(result.stdout)
            (logs / f'{index:02d}-{sha[:10]}.stderr').write_text(result.stderr)
            parsed = parse_build_output(result.stdout)
            passed = step_passed(parsed, result.returncode)
            failed = failed or not passed
            record = dict(index=index, commit=sha, subject=subject, unchanged_rebuild=unchanged,
                          returncode=result.returncode, seconds=round(seconds, 3),
                          passed=passed, **parsed)
            label = 'no-change rebuild' if unchanged else subject[:60]
            print(f"[{index:02d}] {sha[:10]} {'PASS' if passed else 'FAIL'} "
                  f"mode={parsed['mode']} reason={parsed['reason']} written={parsed['written']} "
                  f"skipped={parsed['skipped']} removed={parsed['removed']} verify={parsed['verify']} "
                  f"{seconds:.2f}s (build + verify)  {label}")
            if parsed['mode'] == 'incremental' and args.show_written and out.is_dir():
                # --verify builds into its own temp dir, so mtimes under `out`
                # only move for files the incremental build really wrote.
                shown, total = files_written_since(out, start_ns, args.show_written)
                record.update(written_files=shown, written_files_total=total)
                for path in shown:
                    print(f'       wrote {path}')
                if total > len(shown):
                    print(f'       ... and {total - len(shown)} more')
            if not passed:
                tail = (result.stdout + result.stderr).strip().splitlines()[-25:]
                print('       ' + '\n       '.join(tail))
            records.append(record)
        summary = dict(site=str(site), binary=str(binary), commits=len(commits),
                       steps=len(records), failed=[r['commit'] for r in records if not r['passed']],
                       incremental_steps=sum(r['mode'] == 'incremental' for r in records),
                       full_steps=sum(r['mode'] == 'full' for r in records),
                       load1_end=round(os.getloadavg()[0], 2), records=records)
        text = json.dumps(summary, indent=2, ensure_ascii=False)
        (root / 'summary.json').write_text(text)
        if args.summary:
            args.summary.write_text(text)
        print(f"steps={summary['steps']} incremental={summary['incremental_steps']} "
              f"full={summary['full_steps']} failed={len(summary['failed'])}")
        print(f"load1 at end: {summary['load1_end']:.2f}")
    finally:
        if args.keep or failed:
            print(f'kept {root} (summary.json, logs/, out/)')
        else:
            shutil.rmtree(root, ignore_errors=True)
    return 1 if failed else 0


if __name__ == '__main__':
    sys.exit(main())
