#!/usr/bin/env python3
"""Check reproducible bundles and their inventory without installing on the host."""
import hashlib
import json
from pathlib import Path
import subprocess
import tarfile
import tempfile

ROOT=Path(__file__).resolve().parents[1]
with tempfile.TemporaryDirectory(prefix='union-artifact-') as temp:
    artifacts=[]
    for name in ('first','second'):
        path=Path(temp)/(name+'.tar.gz')
        subprocess.run(['python3',str(ROOT/'scripts/package-release.py'),'--arch','arm64','--out',str(path)],check=True,stdout=subprocess.DEVNULL)
        artifacts.append(path)
    assert artifacts[0].read_bytes()==artifacts[1].read_bytes(), 'same input did not produce same archive'
    with tarfile.open(artifacts[0]) as tar:
        names=tar.getnames()
        assert len(names)==len(set(names))
        assert all(not n.startswith('/') and '..' not in Path(n).parts for n in names)
        assert {'bin/union','bin/union-agent','bin/restic','install-agent.sh','union-agent.service','release.json','SHA256SUMS'} <= set(names)
        sums=tar.extractfile('SHA256SUMS').read().decode().splitlines()
        assert {line.split('  ',1)[1] for line in sums} == set(names)-{'SHA256SUMS'}
        for line in sums:
            digest,name=line.split('  ',1)
            assert hashlib.sha256(tar.extractfile(name).read()).hexdigest()==digest
        manifest=json.load(tar.extractfile('release.json'))
        assert manifest['architecture']=='arm64' and manifest['releaseStatus']=='candidate'
        assert tar.getmember('install-agent.sh').mode==0o755
    old=artifacts[0].read_bytes()
    collision=subprocess.run(['python3',str(ROOT/'scripts/package-release.py'),'--arch','arm64','--out',str(artifacts[0])],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
    assert collision.returncode!=0 and artifacts[0].read_bytes()==old
print('PASS: deterministic tar/gzip, complete SHA256 inventory, platform manifest, executable installer, existing artifact protected')
