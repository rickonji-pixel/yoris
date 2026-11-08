#!/usr/bin/env python3
"""Package verified code, examples, docs and macOS binary; never runtime secrets."""
import hashlib
import json
import os
import pathlib
import re
import zipfile

ROOT = pathlib.Path(__file__).resolve().parents[1]


def main():
    files = [ROOT / name for name in ('go.mod', 'go.sum', '.gitignore', 'TASK_BRIEF.md', 'HANDOFF.md')]
    for folder in ('cmd', 'internal', 'plugins', 'examples', 'scripts', 'tests'):
        files += [p for p in (ROOT / folder).rglob('*')
                  if p.is_file() and p.suffix != '.pyc' and '__pycache__' not in p.parts]
    files += [ROOT / 'outputs' / name for name in
              ('harness', 'README.md', 'PLUGIN_PROTOCOL.md', 'DESIGN.md', 'EVIDENCE.md', 'REVIEW_FIXES.md', 'WEB_GUIDE.md', 'WEB_EVIDENCE.md')]
    files += [ROOT / 'outputs' / name for name in ('OPTIMIZATION_NOTES.md', 'RUNTIME_ANALYSIS.md', 'TOOL_RUNTIME_FIXES.md', 'DISCOVERY_GUIDE.md', 'DISCOVERY_EVIDENCE.md') if (ROOT / 'outputs' / name).is_file()]
    files += [ROOT / 'review' / 'README.md']
    files += [ROOT / 'review' / 'runtime-tools-20261104-1533.md']
    files += list((ROOT / 'outputs' / 'reports').glob('*.md'))
    files += list((ROOT / 'outputs' / 'plugins').glob('*.zip'))
    secrets = [os.environ.get(name, '').encode() for name in ('HARNESS_MODEL_API_KEY','OPENROUTER_API_KEY','REVIEWER_API_KEY')]
    for path in files:
        if path.is_symlink() or not path.is_file():
            raise RuntimeError(f'Expected a regular deliverable: {path.relative_to(ROOT)}')
        content = path.read_bytes()
        if any(secret and secret in content for secret in secrets):
            raise RuntimeError(f'Credential detected; refusing package: {path.relative_to(ROOT)}')
        if re.search(rb'sk-[A-Za-z0-9_-]{24,}', content):
            raise RuntimeError(f'Possible credential detected; refusing package: {path.relative_to(ROOT)}')
    ROOT.joinpath('.work').mkdir(exist_ok=True)
    temporary = ROOT / '.work/harness-source.zip'
    with zipfile.ZipFile(temporary, 'w', zipfile.ZIP_DEFLATED) as archive:
        for path in sorted(set(files)):
            archive.write(path, path.relative_to(ROOT).as_posix())
    with zipfile.ZipFile(temporary) as archive:
        assert archive.testzip() is None
        names = archive.namelist()
        assert not any('.work' in pathlib.PurePosixPath(n).parts or
                       '.harness' in pathlib.PurePosixPath(n).parts or '.harness-mcp' in pathlib.PurePosixPath(n).parts or
                       '.secrets' in pathlib.PurePosixPath(n).parts or
                       pathlib.PurePosixPath(n).is_absolute() for n in names)
        for name in ('cmd/harness/main.go', 'plugins/workspace/main.py',
                     'plugins/reports/main.py', 'examples/echo-plugin/plugin.json',
                     'outputs/harness', 'outputs/README.md', 'outputs/PLUGIN_PROTOCOL.md'):
            assert name in names, name
    target = ROOT / 'outputs/harness-source.zip'
    os.replace(temporary, target)
    result = {'path': str(target), 'files': len(names), 'bytes': target.stat().st_size,
              'sha256': hashlib.sha256(target.read_bytes()).hexdigest(),
              'zip_crc_passed': True, 'runtime_and_secrets_excluded': True}
    (ROOT / '.work/package-check.json').write_text(json.dumps(result, indent=2) + '\n')
    print(json.dumps(result, indent=2))


if __name__ == '__main__':
    main()
