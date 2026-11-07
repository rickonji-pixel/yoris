#!/usr/bin/env python3
"""Create an isolated MCP registry, preserving existing builtin config/enabled state.
Old registry/installations and user files are never modified.
"""
import argparse
import json
from pathlib import Path
import shutil
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[1]

def main():
    parser=argparse.ArgumentParser()
    parser.add_argument('--workspace',default=str(ROOT))
    parser.add_argument('--old-home')
    parser.add_argument('--new-home')
    args=parser.parse_args()
    workspace=Path(args.workspace).resolve()
    old=Path(args.old_home).resolve() if args.old_home else workspace/'.harness'
    target=Path(args.new_home).resolve() if args.new_home else workspace/'.harness-mcp'
    if target.exists():
        raise SystemExit('Target already exists; preserved. Use --new-home for another isolated registry.')
    state={'plugins':{}}
    if (old/'registry.json').exists():
        state=json.loads((old/'registry.json').read_text())
    known={name:ROOT/'plugins'/name for name in ('workspace','reports','files')}
    known['echo']=ROOT/'examples/echo-plugin'
    entries=state.get('plugins',{})
    if not entries:
        entries={name:{'enabled':True} for name in ('workspace','reports')}
    unknown=set(entries)-set(known)
    if unknown:
        raise SystemExit('Unconverted third-party plugins: '+', '.join(sorted(unknown))+'. Migrate their servers before copying the registry.')
    target.parent.mkdir(parents=True,exist_ok=True)
    staging=Path(tempfile.mkdtemp(prefix='.mcp-migration-',dir=target.parent))
    binary=ROOT/'outputs/harness'
    try:
        for name,entry in entries.items():
            command=[str(binary),'--workspace',str(workspace),'--home',str(staging)]
            subprocess.run(command+['install',str(known[name]),'--trust'],check=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
            # Use existing config verbatim, including deliberate empty configuration.
            registry=json.loads((staging/'registry.json').read_text())
            if 'config' in entry:
                registry['plugins'][name]['config']=entry['config']
            (staging/'registry.json').write_text(json.dumps(registry,ensure_ascii=False,indent=2)+'\n')
            if entry.get('enabled',False):
                subprocess.run(command+['enable',name],check=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
        # Revalidate enabled configuration before publishing. No tools are executed.
        subprocess.run([str(binary),'--workspace',str(workspace),'--home',str(staging),'tools'],check=True,stdout=subprocess.DEVNULL)
        staging.rename(target)
    finally:
        if staging.exists():shutil.rmtree(staging)
    print('MCP registry ready:',target)
    print('Previous registry preserved:',old)

if __name__=='__main__':main()
