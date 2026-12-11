#!/usr/bin/env python3
"""Measure observed /alive interruptions (sampling interval is part of evidence)."""
import json
from pathlib import Path
import time
import urllib.request

assert Path('/etc/union-disposable-vm').is_file()
root=Path('/root/union-test')
started=time.monotonic();down=None;intervals=[];samples=0
(root/'probe-ready').touch()
while time.monotonic()-started<240 and not (root/'probe-stop').exists():
    try:
        with urllib.request.urlopen('http://127.0.0.1:18080/alive',timeout=.5) as r:
            healthy=r.status==200
    except OSError:
        healthy=False
    now=time.monotonic();samples+=1
    if not healthy and down is None: down=now
    if healthy and down is not None: intervals.append(now-down);down=None
    time.sleep(.05)
if down is not None: intervals.append(time.monotonic()-down)
print(json.dumps({'sampleIntervalSeconds':.05,'requestTimeoutSeconds':.5,'samples':samples,'observedOutageSeconds':intervals,'maxObservedOutageSeconds':max(intervals,default=0),'notAnExactStopDuration':True}),flush=True)
