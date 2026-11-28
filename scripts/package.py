#!/usr/bin/env python3
"""Package verified code, examples, docs and macOS binary; never runtime secrets."""
import hashlib
import json
import io
import os
import pathlib
import re
import zipfile

ROOT = pathlib.Path(__file__).resolve().parents[1]


def main():
    files = [ROOT / name for name in ('go.mod', 'go.sum', '.gitignore', 'README.md', 'TASK_BRIEF.md', 'HANDOFF.md')]
    for folder in ('cmd', 'internal', 'plugins', 'examples', 'scripts', 'tests'):
        files += [p for p in (ROOT / folder).rglob('*')
                  if p.is_file() and p.suffix != '.pyc' and '__pycache__' not in p.parts]
    files += [ROOT / 'outputs' / name for name in
              ('yoris', 'harness', 'README.md', 'PLUGIN_PROTOCOL.md', 'DESIGN.md', 'EVIDENCE.md', 'REVIEW_FIXES.md', 'WEB_GUIDE.md', 'WEB_EVIDENCE.md')]
    files += [ROOT / 'outputs' / name for name in ('OPTIMIZATION_NOTES.md', 'RUNTIME_ANALYSIS.md', 'TOOL_RUNTIME_FIXES.md', 'DISCOVERY_GUIDE.md', 'DISCOVERY_EVIDENCE.md') if (ROOT / 'outputs' / name).is_file()]
    files += [ROOT / 'sandbox/Dockerfile']
    files += [ROOT / 'outputs' / name for name in (
        'SANDBOX.md', 'EXECUTOR.md', 'RECOVERY.md', 'HARNESS_KEY_POINTS.md', 'CLOUD_AGENT_CONTEXT.md')]
    files += sorted((ROOT / 'outputs/figures').glob('*.svg'))
    files += [ROOT / 'review' / 'README.md']
    files += [ROOT / 'review' / 'runtime-tools-20261104-1533.md']
    files += list((ROOT / 'outputs' / 'reports').glob('*.md'))
    # Build the two example install packages from the same sources as the host.
    # Cached ZIPs in outputs/plugins may still contain the old plugin protocol.
    examples = {'echo-plugin': ROOT / 'examples/echo-plugin', 'files-plugin': ROOT / 'plugins/files'}
    secrets = [os.environ.get(name, '').encode() for name in ('HARNESS_MODEL_API_KEY','OPENROUTER_API_KEY','REVIEWER_API_KEY')]
    local_config = ROOT / 'config/service.local.json'
    if local_config.is_file():
        config = json.loads(local_config.read_text())
        secrets += [value.encode() for value in (
            config.get('model', {}).get('api_key'),
            config.get('cos', {}).get('secret_id'),
            config.get('cos', {}).get('secret_key'),
        ) if value]
    for path in files:
        if path.is_symlink() or not path.is_file():
            raise RuntimeError(f'Expected a regular deliverable: {path.relative_to(ROOT)}')
        content = path.read_bytes()
        if any(secret and secret in content for secret in secrets):
            raise RuntimeError(f'Credential detected; refusing package: {path.relative_to(ROOT)}')
        # Go stores adjacent string constants together. In particular the suffix
        # of the ordinary prefix "task-" must not be parsed as a token header.
        if re.search(rb'(?<![A-Za-z0-9_])sk-[A-Za-z0-9_-]{24,}', content):
            raise RuntimeError(f'Possible credential detected; refusing package: {path.relative_to(ROOT)}')
    ROOT.joinpath('.work').mkdir(exist_ok=True)
    temporary = ROOT / '.work/harness-source.zip'
    with zipfile.ZipFile(temporary, 'w', zipfile.ZIP_DEFLATED) as archive:
        for path in sorted(set(files)):
            archive.write(path, path.relative_to(ROOT).as_posix())
        for name, source in examples.items():
            zipped = io.BytesIO()
            with zipfile.ZipFile(zipped, 'w', zipfile.ZIP_DEFLATED) as plugin:
                for path in files:
                    if path.is_relative_to(source):
                        plugin.write(path, str(path.relative_to(source.parent)))
            archive.writestr(f'outputs/plugins/{name}.zip', zipped.getvalue())
    with zipfile.ZipFile(temporary) as archive:
        assert archive.testzip() is None
        names = archive.namelist()
        assert not any('.work' in pathlib.PurePosixPath(n).parts or
                       '.harness' in pathlib.PurePosixPath(n).parts or '.harness-mcp' in pathlib.PurePosixPath(n).parts or
                       '.secrets' in pathlib.PurePosixPath(n).parts or
                       pathlib.PurePosixPath(n).is_absolute() for n in names)
        for name in ('cmd/harness/main.go', 'plugins/workspace/main.py',
                     'plugins/reports/main.py', 'examples/echo-plugin/plugin.json',
                     'outputs/harness', 'outputs/README.md', 'outputs/PLUGIN_PROTOCOL.md',
                     'sandbox/Dockerfile', 'outputs/SANDBOX.md', 'internal/webapp/static/wire-json.js'):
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
