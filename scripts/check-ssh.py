#!/usr/bin/env python3
"""Real OpenSSH integration, ONLY in the disposable testing container.

Creates temporary client/host keys and loopback sshd; touches no host SSH config.
The agent must be installed at /usr/local/bin/union-agent by Containerfile.
"""
import argparse
import json
import os
from pathlib import Path
import signal
import socket
import sqlite3
import subprocess
import tempfile
import time

import importlib.util

lifecycle_spec = importlib.util.spec_from_file_location("lifecycle", Path(__file__).with_name("check-agent-lifecycle.py"))
lifecycle = importlib.util.module_from_spec(lifecycle_spec)
lifecycle_spec.loader.exec_module(lifecycle)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("controller", type=Path)
    args = parser.parse_args()
    if not Path("/etc/union-agent-disposable-test-host").exists() or os.geteuid() != 0:
        raise SystemExit("requires the disposable testing container, running as root")
    controller = str(args.controller.resolve(strict=True))
    agent = "/usr/local/bin/union-agent"
    processes = []
    with tempfile.TemporaryDirectory(prefix="union-ssh-", dir="/root") as temp:
        root = Path(temp)
        state = root / "state"
        inventory = root / "hosts.json"
        identity = root / "client key"
        hostkey = root / "host-key"
        wrongkey = root / "wrong-key"
        known = root / "known hosts"
        missing = root / "unknown hosts"
        wrong = root / "wrong hosts"
        log = root / "sshd.log"
        for key in (identity, hostkey, wrongkey):
            subprocess.run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", str(key)], check=True)
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            port = listener.getsockname()[1]
        def trusted(key):
            return f"[127.0.0.1]:{port} " + Path(str(key) + ".pub").read_text()
        known.write_text(trusted(hostkey))
        missing.write_text("")
        wrong.write_text(trusted(wrongkey))
        for file in (known, missing, wrong):
            file.chmod(0o600)
        Path("/run/sshd").mkdir(mode=0o755, exist_ok=True)
        config = root / "sshd_config"
        config.write_text(f'''Port {port}
ListenAddress 127.0.0.1
HostKey {hostkey}
PidFile {root}/sshd.pid
AuthorizedKeysFile "{identity}.pub"
PermitRootLogin prohibit-password
PasswordAuthentication no
KbdInteractiveAuthentication no
PubkeyAuthentication yes
UsePAM yes
StrictModes yes
AllowUsers root
AllowTcpForwarding no
X11Forwarding no
PermitTunnel no
LogLevel ERROR
''')
        def start_agent():
            p = subprocess.Popen([agent, "serve", "--runtime", "disabled", "--state-dir", str(state), "--socket", "/run/union-agent/agent.sock"], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            processes.append(p)
            lifecycle.wait_ready(p)
            return p
        def run(*command, input=None, expected=0):
            p = subprocess.run([controller, *command], input=input, capture_output=True, text=True, timeout=30)
            assert p.returncode == expected, (command, p.returncode, p.stdout, p.stderr, log.read_text())
            assert "secret-canary" not in p.stdout + p.stderr
            return p
        def rpc(*command, input=None, expected=0):
            return json.loads(run(*command, "--host", "a", "--inventory", str(inventory), input=input, expected=expected).stdout)
        try:
            sshd = subprocess.Popen(["/usr/sbin/sshd", "-D", "-e", "-f", str(config)], stdout=subprocess.DEVNULL, stderr=log.open("w"))
            processes.append(sshd)
            deadline = time.monotonic() + 10
            while True:
                try:
                    with socket.create_connection(("127.0.0.1", port), timeout=0.2):
                        break
                except OSError:
                    if sshd.poll() is not None or time.monotonic() > deadline:
                        raise RuntimeError("sshd startup failed: " + log.read_text())
                    time.sleep(0.05)
            service = start_agent()
            for name, trust in (("a", known), ("unknown", missing), ("wrong", wrong)):
                run("hosts", "add", "--inventory", str(inventory), "--name", name, "--address", "127.0.0.1", "--port", str(port), "--user", "root", "--identity-file", str(identity), "--known-hosts-file", str(trust))
            for name in ("unknown", "wrong"):
                p = run("capabilities", "--host", name, "--inventory", str(inventory), expected=1)
                assert "host key verification failed" in p.stderr
            assert rpc("capabilities")["result"]["executorEnabled"] is True
            assert rpc("capabilities")["result"]["runtimeEnabled"] is False
            # Local validation produces a canonical JSON test resource without YAML dependencies.
            document = {
                "apiVersion": "union/v1", "kind": "Nepod", "metadata": {"id": "vault"},
                "spec": {"state": "running", "container": {
                    "image": "vaultwarden/server@sha256:efb3cde962015fcc036b2ea625242248611943b27212ebf4392841fb30fad055",
                    "mounts": [{"data": "vault-data", "target": "/data"}],
                    "ports": [{"hostIP": "127.0.0.1", "hostPort": 8080, "containerPort": 80}],
                    "environment": {"DOMAIN": "https://secret-canary.example.com"},
                    "secrets": {"ADMIN_TOKEN": "vault-token"},
                    "healthcheck": {"type": "http", "url": "http://127.0.0.1:8080/alive", "timeout": "5s"}},
                    "data": [{"id": "vault-data"}]}}
            def apply(request_id="create-vault", generation="0", expected=0):
                return rpc("apply", "--file", "-", "--request-id", request_id, "--expected-generation", generation, input=json.dumps(document), expected=expected)
            assert apply(expected=1)["error"]["code"] == "reference_not_found"
            secret = state / "secrets" / "vault-token"
            secret.write_text("secret-canary")
            secret.chmod(0o600)
            first = apply()["result"]
            assert apply()["result"] == first
            assert apply("stale", expected=1)["error"]["code"] == "generation_conflict"
            document["spec"]["state"] = "suspended"
            assert apply(expected=1)["error"]["code"] == "idempotency_conflict"
            request = {"apiVersion": "union/v1", "method": "apply", "requestID": "lost-reply", "expectedGeneration": 1, "resource": document}
            # Send through real SSH and deliberately discard its reply. Observe the
            # commit through read-only SQLite before killing the transport/daemon.
            connection = subprocess.Popen(["/usr/bin/ssh", "-F", "/dev/null", "-T", "-oBatchMode=yes", "-oStrictHostKeyChecking=yes", f'-oUserKnownHostsFile="{known}"', "-oGlobalKnownHostsFile=/dev/null", "-oIdentitiesOnly=yes", "-i", str(identity), "-p", str(port), "root@127.0.0.1", "/usr/local/bin/union-agent rpc"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            processes.append(connection)
            connection.stdin.write(json.dumps(request).encode())
            connection.stdin.close()
            connection.stdin = None
            deadline = time.monotonic() + 10
            while True:
                with sqlite3.connect(f"file:{state}/state.db?mode=ro", uri=True) as db:
                    row = db.execute("SELECT operation_id FROM requests WHERE id='lost-reply'").fetchone()
                if row:
                    break
                if time.monotonic() > deadline:
                    raise RuntimeError("SSH request was not committed")
                time.sleep(0.02)
            if connection.poll() is None:
                connection.kill()
            connection.communicate(timeout=10)  # discard response
            service.kill()
            service.communicate(timeout=10)
            service = start_agent()
            secret.unlink()  # retries must precede mutable reference checks
            retried = apply("lost-reply", "1")["result"]
            assert retried["operationID"] == row[0] and retried["generation"] == 2
            operation = rpc("operation", "get", "--id", row[0])["result"]
            assert operation["status"] == "queued"
            deadline = time.monotonic() + 5
            while operation["execution"]["phase"] != "waiting_driver":
                if time.monotonic() > deadline:
                    raise RuntimeError("executor did not inspect the queued operation")
                time.sleep(0.05)
                operation = rpc("operation", "get", "--id", row[0])["result"]
            assert operation["execution"]["errorCode"] == "driver_unavailable"
            assert operation["steps"][-1]["phase"] == "waiting-driver"
            status = rpc("status", "--kind", "Nepod", "--id", "vault")["result"]
            assert status["resource"]["generation"] == 2 and status["resource"]["appliedGeneration"] == 0
            # Stage 11: live operator view, partial fleet failure and safe text/JSON.
            assert status["agentVersion"] and status["host"]["os"] == "linux"
            assert status["host"]["cpus"] > 0 and status["host"]["memoryTotalBytes"] > 0
            assert status["host"]["stateFreeBytes"] > 0
            assert status["resource"]["protectionState"] == "unconfigured"
            assert status["resource"]["latestOperation"]["nextAction"]
            assert status["operations"] and status["observedAt"]
            text = run("status", "--host", "a", "--inventory", str(inventory), "--format", "text").stdout
            assert "accepted=2 applied=0" in text and "phase=waiting_driver" in text
            assert "Backups: unconfigured" in text and "restore_not_verified" in text
            fleet = json.loads(run("status", "--all", "--inventory", str(inventory), expected=1).stdout)
            hosts = {h["name"]: h for h in fleet["hosts"]}
            assert hosts["a"]["reachable"] and hosts["a"]["complete"]
            assert hosts["a"]["status"]["resources"][0]["generation"] == 2
            for name in ("unknown", "wrong"):
                assert not hosts[name]["reachable"] and not hosts[name]["complete"]
                assert hosts[name]["errorCode"] == "agent_unavailable" and hosts[name]["nextAction"]
            text = run("status", "--all", "--inventory", str(inventory), "--format", "text", expected=1).stdout
            assert "VPS a" in text and "VPS unknown" in text and "VPS wrong" in text
            assert "agent_unavailable" in text
            assert "a" in run("hosts", "list", "--inventory", str(inventory), "--format", "text").stdout
            service.send_signal(signal.SIGTERM)
            stdout, stderr = service.communicate(timeout=10)
            assert service.returncode == 0 and not stdout and b"secret-canary" not in stderr
            print("PASS: real SSH, inventory, strict host keys, spaced key paths, admission, conflicts, discarded reply, SIGKILL restart, same operation, redacted status, stage11 fleet/text/JSON/host capacity")
        finally:
            for process in reversed(processes):
                if process.poll() is None:
                    process.kill()
                process.communicate(timeout=10)


if __name__ == "__main__":
    main()
