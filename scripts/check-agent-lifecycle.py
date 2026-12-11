#!/usr/bin/env python3
"""Black-box signal/lock/restart smoke test; only creates disposable local state."""

import argparse
import json
import os
from pathlib import Path
import select
import signal
import subprocess
import tempfile
import time


def wait_ready(process, timeout=15):
    deadline = time.monotonic() + timeout
    # Read unbuffered bytes: buffered readline can hide already-read events from select.
    pending = b""
    while time.monotonic() < deadline:
        readable, _, _ = select.select([process.stderr], [], [], 0.1)
        if readable:
            chunk = os.read(process.stderr.fileno(), 4096)
            if not chunk:
                raise RuntimeError("agent exited before readiness")
            pending += chunk
            while b"\n" in pending:
                line, pending = pending.split(b"\n", 1)
                event = json.loads(line)
                if event.get("msg") == "agent_ready":
                    return event
        if process.poll() is not None:
            raise RuntimeError("agent exited before readiness")
    raise RuntimeError("agent readiness timed out")


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("binary", type=Path)
    args = parser.parse_args()
    binary = str(args.binary.resolve(strict=True))
    processes = []
    with tempfile.TemporaryDirectory(prefix="union-agent-smoke-", dir="/tmp") as temporary:
        state = Path(temporary) / "state"
        command = [binary, "serve", "--runtime", "disabled", "--state-dir", str(state), "--shutdown-timeout", "3s"]

        def start():
            process = subprocess.Popen(command, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            processes.append(process)
            event = wait_ready(process)
            assert event["executor_enabled"] is True
            assert event["runtime_enabled"] is False
            assert event["schema_version"] > 0
            return process

        try:
            first = start()
            duplicate = subprocess.run(command, capture_output=True, timeout=10)
            assert duplicate.returncode == 1
            assert b'"code":"state_locked"' in duplicate.stderr
            first.send_signal(signal.SIGTERM)
            stdout, stderr = first.communicate(timeout=10)
            assert first.returncode == 0 and stdout == b""
            assert b'"msg":"agent_stopped"' in stderr
            assert (state / "state.db").is_file()
            assert (state / "state.db").stat().st_mode & 0o777 == 0o600

            second = start()
            second.kill()
            second.communicate(timeout=10)
            assert second.returncode == -signal.SIGKILL

            third = start()
            third.send_signal(signal.SIGTERM)
            third.communicate(timeout=10)
            assert third.returncode == 0

            (state / "state.db").unlink()
            missing = subprocess.run(command, capture_output=True, timeout=10)
            assert missing.returncode == 1
            assert b'"code":"state_missing"' in missing.stderr
            assert not (state / "state.db").exists()
            print("PASS: readiness, exclusive owner, SIGTERM, SIGKILL restart, private DB, missing-state refusal")
        finally:
            for process in processes:
                if process.poll() is None:
                    process.kill()
                process.communicate(timeout=10)


if __name__ == "__main__":
    main()
