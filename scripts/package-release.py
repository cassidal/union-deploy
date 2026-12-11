#!/usr/bin/env python3
"""Create a checksummed, reproducible offline install bundle from built binaries."""
import argparse
import gzip
import hashlib
import json
from pathlib import Path
import shutil
import struct
import tarfile
import tempfile

ROOT = Path(__file__).resolve().parents[1]


def sha(path):
    with path.open('rb') as f:
        return hashlib.file_digest(f, 'sha256').hexdigest()


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--arch', choices=('amd64', 'arm64'), required=True)
    p.add_argument('--out', type=Path, required=True)
    args = p.parse_args()
    if args.out.exists():
        p.error('output already exists; choose a new artifact name')
    lock = json.loads((ROOT / 'toolchain.lock.json').read_text())
    sources = sorted(path for base in ('cmd', 'internal', 'deploy', 'docs', 'examples', 'scripts')
                     for path in (ROOT / base).rglob('*')
                     if path.is_file() and '__pycache__' not in path.parts and 'results' not in path.parts)
    sources += [ROOT / n for n in ('go.mod', 'go.sum', 'Makefile', 'toolchain.lock.json', 'README.md')]
    source_digest = hashlib.sha256(''.join(f'{sha(f)}  {f.relative_to(ROOT)}\n' for f in sorted(sources)).encode()).hexdigest()
    with tempfile.TemporaryDirectory(prefix='union-release-') as temp:
        bundle = Path(temp)
        (bundle / 'bin').mkdir()
        for name in ('union', 'union-agent'):
            shutil.copyfile(ROOT / 'bin' / ('linux-' + args.arch) / name, bundle / 'bin' / name)
        shutil.copyfile(ROOT / 'bin/tools' / ('restic-linux_' + args.arch), bundle / 'bin/restic')
        for binary in (bundle / 'bin').iterdir():
            with binary.open('rb') as f:
                header=f.read(20)
            expected_machine={'amd64':62,'arm64':183}[args.arch]
            if len(header)!=20 or header[:6]!=b'\x7fELF\x02\x01' or struct.unpack('<H',header[18:20])[0]!=expected_machine:
                raise SystemExit('binary architecture does not match release: '+binary.name)
        shutil.copyfile(ROOT / 'scripts/install-agent.sh', bundle / 'install-agent.sh')
        shutil.copyfile(ROOT / 'deploy/systemd/union-agent.service', bundle / 'union-agent.service')
        shutil.copyfile(ROOT / 'toolchain.lock.json', bundle / 'toolchain.lock.json')
        shutil.copytree(ROOT / 'examples', bundle / 'examples')
        shutil.copytree(ROOT / 'docs', bundle / 'docs')
        manifest = {'formatVersion': 1, 'releaseStatus': 'candidate', 'os': 'linux', 'architecture': args.arch,
                    'sourceSHA256': source_digest, 'runtime': lock['runtime'],
                    'binarySHA256': {f.name: sha(f) for f in sorted((bundle / 'bin').iterdir())}}
        (bundle / 'release.json').write_text(json.dumps(manifest, indent=2) + '\n')
        files = sorted(f for f in bundle.rglob('*') if f.is_file())
        (bundle / 'SHA256SUMS').write_text(''.join(f'{sha(f)}  {f.relative_to(bundle)}\n' for f in files))
        args.out.parent.mkdir(parents=True, exist_ok=True)
        # Exclusive output, normalized tar metadata and gzip timestamp.
        with args.out.open('xb') as output, gzip.GzipFile(filename='', mode='wb', fileobj=output, mtime=0) as gz, tarfile.open(fileobj=gz, mode='w|') as tar:
            for f in sorted(f for f in bundle.rglob('*') if f.is_file()):
                name = str(f.relative_to(bundle))
                info = tarfile.TarInfo(name)
                info.size = f.stat().st_size
                info.mode = 0o755 if name.startswith('bin/') or name == 'install-agent.sh' else 0o644
                with f.open('rb') as data:
                    tar.addfile(info, data)
        digest = sha(args.out)
        args.out.with_suffix(args.out.suffix + '.sha256').write_text(f'{digest}  {args.out.name}\n')
        print(json.dumps({'artifact': str(args.out), 'sha256': digest, 'sourceSHA256': source_digest}))


if __name__ == '__main__':
    main()
