#!/usr/bin/env python3
"""Kill/reboot only when a new backup has durably confirmed stopping Vaultwarden."""
import json
import os
from pathlib import Path
import signal
import sqlite3
import subprocess
import sys
import time

assert Path('/etc/union-disposable-vm').is_file()
action = sys.argv[1]
assert action in ('kill', 'reboot')
root = Path('/root/union-test')
# A sqlite3 connection used as a context manager commits or rolls back, but
# does not close. Reuse one read-only connection for the entire polling loop.
db = sqlite3.connect('file:/var/lib/union-agent/state.db?mode=ro', uri=True, isolation_level=None)
cutoff = db.execute('SELECT coalesce(max(rowid),0) FROM operations').fetchone()[0]
pid = int(subprocess.check_output(['systemctl', 'show', '--property=MainPID', '--value', 'union-agent']))
assert pid > 1
(root / 'watch-ready').touch()
end = time.monotonic() + 180
while time.monotonic() < end:
    row = db.execute("SELECT b.operation_id FROM local_backups b JOIN operations o ON o.id=b.operation_id WHERE o.rowid>? AND b.phase='copying' AND b.stop_confirmed=1 AND o.status='running'", (cutoff,)).fetchone()
    if row:
        os.kill(pid, signal.SIGSTOP)
        # Persist evidence outside the database before abrupt power/reboot.
        with (root / 'crash-evidence.json').open('w') as f:
            json.dump({'operationID': row[0], 'action': action, 'stopConfirmed': True}, f)
            f.flush(); os.fsync(f.fileno())
        if action == 'kill':
            os.kill(pid, signal.SIGKILL)
        else:
            subprocess.run(['reboot', '-f'], check=True)
        sys.exit(0)
    time.sleep(.002)
raise SystemExit('backup stop window was not observed')
