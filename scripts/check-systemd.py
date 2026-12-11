#!/usr/bin/env python3
"""Run ONLY inside the disposable deploy/testing image, never on a real VPS.

Exercises the installed unit and a child-process fixture in that isolated host.
"""

import json
import os
from pathlib import Path
import sqlite3
import subprocess
import time


def command(*args, check=True):
    return subprocess.run(args, check=check, capture_output=True, text=True, timeout=15)


def wait_for(predicate, timeout=20):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return
        time.sleep(0.1)
    raise RuntimeError("systemd check timed out")


def events():
    output = command("journalctl", "-u", "union-agent", "--no-pager", "-o", "cat").stdout
    result = []
    for line in output.splitlines():
        try:
            result.append(json.loads(line))
        except json.JSONDecodeError:
            pass
    return result


def main_pid():
    return int(command("systemctl", "show", "union-agent", "--property=MainPID", "--value").stdout.strip())


def terminated(pid):
    try:
        state = Path(f"/proc/{pid}/stat").read_text().rsplit(") ", 1)[1][0]
        return state == "Z"
    except FileNotFoundError:
        return True


def main():
    # The marker is baked into the testing image, never installed with the unit.
    if not Path("/etc/union-agent-disposable-test-host").is_file():
        raise SystemExit("refusing to modify services outside the disposable test image")
    unit = Path("/etc/systemd/system/union-agent.service")
    command("systemd-analyze", "verify", str(unit))
    command("systemctl", "start", "union-agent")
    wait_for(lambda: any(e.get("msg") == "agent_ready" for e in events()))
    original_pid = main_pid()
    assert original_pid > 0
    duplicate = command("/usr/local/bin/union-agent", "serve", check=False)
    assert duplicate.returncode == 1 and '"code":"state_locked"' in duplicate.stderr

    database = Path("/var/lib/union-agent/state.db")
    original_inode = database.stat().st_ino
    command("systemctl", "kill", "--kill-whom=main", "--signal=SIGKILL", "union-agent")
    wait_for(lambda: main_pid() not in (0, original_pid))
    wait_for(lambda: sum(e.get("msg") == "agent_ready" for e in events()) >= 2)
    assert database.stat().st_ino == original_inode
    command("systemctl", "stop", "union-agent")
    assert command("systemctl", "show", "union-agent", "--property=Result", "--value").stdout.strip() == "success"
    assert any(e.get("msg") == "agent_stopped" for e in events())

    # A newer schema must fail startup without rewriting or resetting the DB.
    with sqlite3.connect(database) as connection:
        connection.execute("PRAGMA user_version=999")
    command("systemctl", "start", "union-agent", check=False)
    wait_for(lambda: any(e.get("code") == "unsupported_schema" for e in events()))
    command("systemctl", "stop", "union-agent")
    with sqlite3.connect(database) as connection:
        assert connection.execute("PRAGMA user_version").fetchone()[0] == 999

    # Use the real unit's cgroup policy with an uncooperative parent and child.
    fixture = Path("/usr/local/bin/union-agent-child-test")
    fixture.write_text("#!/bin/sh\ntrap '' TERM\nsleep 300 &\nprintf '%s %s\\n' \"$$\" \"$!\" > /run/union-agent/children\nwait\n")
    fixture.chmod(0o755)
    child_unit = unit.read_text().replace(
        "ExecStart=/usr/local/bin/union-agent serve --state-dir /var/lib/union-agent --shutdown-timeout 20s",
        "ExecStart=/usr/local/bin/union-agent-child-test",
    ).replace("TimeoutStopSec=30s", "TimeoutStopSec=1s").replace("Restart=on-failure", "Restart=no")
    Path("/etc/systemd/system/union-agent-child-test.service").write_text(child_unit)
    command("systemctl", "daemon-reload")
    command("systemctl", "start", "union-agent-child-test")
    pidfile = Path("/run/union-agent/children")
    wait_for(lambda: pidfile.exists() and len(pidfile.read_text().split()) == 2)
    pids = [int(value) for value in pidfile.read_text().split()]
    command("systemctl", "stop", "union-agent-child-test")
    wait_for(lambda: all(terminated(pid) for pid in pids))
    print("PASS: systemd unit, readiness, exclusive owner, crash restart, graceful stop, future-schema refusal, cgroup child cleanup")


if __name__ == "__main__":
    main()
