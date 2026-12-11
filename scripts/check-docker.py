#!/usr/bin/env python3
"""Destructive failure tests only inside the isolated Docker-in-Docker fixture.

Never mount a host Docker socket or production agent state into this fixture.
"""
import argparse
import importlib.util
import hashlib
import json
import os
from pathlib import Path
import signal
import shutil
import sqlite3
import subprocess
import tempfile
import time
import urllib.request
import urllib.parse
import urllib.error

spec = importlib.util.spec_from_file_location("lifecycle", Path(__file__).with_name("check-agent-lifecycle.py"))
lifecycle = importlib.util.module_from_spec(spec)
spec.loader.exec_module(lifecycle)
IMAGE = "vaultwarden/server@sha256:efb3cde962015fcc036b2ea625242248611943b27212ebf4392841fb30fad055"


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("binaries", type=Path)
    parser.add_argument("--manage-daemon", action="store_true", help="start and restart Docker inside an otherwise empty test host")
    parser.add_argument("--check-backup", action="store_true", help="exercise local backup and interrupted-copy recovery")
    parser.add_argument("--check-restore", action="store_true", help="verify isolated restore, corruption rejection and agent crash recovery (includes backup checks)")
    parser.add_argument("--check-remote", action="store_true", help="exercise three agents and independent encrypted backup receivers")
    parser.add_argument("--check-schedule", action="store_true", help="exercise autonomous schedule, retry and staging backpressure")
    parser.add_argument("--check-recovery", action="store_true", help="recover without A/database/registry and exercise trusted retention")
    args = parser.parse_args()
    if args.check_recovery:
        args.check_remote = True
    if args.check_schedule:
        args.check_remote = True
    if args.check_remote:
        args.check_restore = True
    if args.check_restore:
        args.check_backup = True
    if not Path("/etc/union-agent-disposable-docker-host").is_file():
        raise SystemExit("requires disposable Docker-in-Docker fixture")
    binary = args.binaries.resolve()
    children = []
    container_ids = []
    daemon = None
    def docker(*args):
        return subprocess.check_output(["docker", *args], text=True).strip()
    def wait(check, timeout=420):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            value = check()
            if value:
                return value
            time.sleep(0.25)
        raise AssertionError("condition timed out")
    # Ubuntu 26.04 can mount /tmp as tmpfs. Keep the multiple real image
    # archives and verified restores on the disposable guest disk.
    with tempfile.TemporaryDirectory(prefix="union-docker-", dir="/var/tmp") as temp:
        root = Path(temp)
        state = root / "state"
        socket = root / "agent.sock"
        def start_daemon():
            log = open(root / "dockerd.log", "ab")
            try:
                p = subprocess.Popen(["dockerd", "--host=unix:///var/run/docker.sock", "--storage-driver=vfs"], stdout=log, stderr=log)
            finally:
                log.close()
            wait(lambda: subprocess.run(["docker", "info"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0, 60)
            assert p.poll() is None
            return p
        def start(state_dir=state, socket_path=socket, extra=()):
            p = subprocess.Popen([str(binary / "union-agent"), "serve", "--runtime", "docker", "--state-dir", str(state_dir), "--socket", str(socket_path), *extra], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            children.append(p)
            ready = lifecycle.wait_ready(p)
            assert ready["runtime_enabled"] is True
            return p
        def command(*args, input=None, endpoint=socket):
            p = subprocess.run([str(binary / "union"), *args, "--socket", str(endpoint)], input=input, text=True, capture_output=True, timeout=30)
            assert p.returncode == 0, (args, p.stdout, p.stderr)
            assert "test-admin-secret" not in p.stdout + p.stderr
            return json.loads(p.stdout)["result"]
        document = {"apiVersion": "union/v1", "kind": "Nepod", "metadata": {"id": "vault"}, "spec": {
            "state": "running", "container": {
                "image": IMAGE, "mounts": [{"data": "vault-data", "target": "/data"}],
                "ports": [{"hostIP": "127.0.0.1", "hostPort": 18080, "containerPort": 80}],
                "environment": {"DOMAIN": "http://127.0.0.1:18080", "SIGNUPS_ALLOWED": "true"},
                "secrets": {"ADMIN_TOKEN": "admin-token"},
                "healthcheck": {"type": "http", "url": "http://127.0.0.1:18080/alive", "timeout": "2s"}},
            "data": [{"id": "vault-data"}]}}
        generation = 1
        def apply(request_id, generation):
            return command("apply", "--file", "-", "--request-id", request_id, "--expected-generation", str(generation), input=json.dumps(document))
        def done(op, endpoint=socket):
            view = command("operation", "get", "--id", op["operationID"], endpoint=endpoint)
            assert view.get("execution", {}).get("phase") != "blocked", view
            assert view["status"] not in ("failed", "superseded"), view
            return view["status"] == "completed"
        def status():
            return command("status", "--kind", "Nepod", "--id", "vault")["resource"]
        def inspect(cid):
            return json.loads(docker("inspect", cid))[0]
        def http(path, body=None, token=None):
            headers = {"Accept": "application/json", "Device-Type": "8"}
            if token:
                headers["Authorization"] = "Bearer " + token
            if body is not None:
                headers["Content-Type"] = "application/json"
                body = json.dumps(body).encode()
            request = urllib.request.Request("http://127.0.0.1:18080" + path, data=body, headers=headers)
            try:
                with urllib.request.urlopen(request, timeout=5) as response:
                    raw = response.read()
                    return json.loads(raw) if raw else None
            except urllib.error.HTTPError as error:
                raise AssertionError((path, error.code, error.read().decode())) from error
        try:
            if args.manage_daemon:
                daemon = start_daemon()
            if args.check_recovery:
                # First registry download is fixture setup, outside the agent's
                # bounded per-step timeout; disaster recovery below cannot pull.
                subprocess.run(["docker", "pull", IMAGE], check=True, timeout=600)
            service = start()
            (state / "secrets" / "admin-token").write_text("test-admin-secret\n")
            (state / "secrets" / "admin-token").chmod(0o600)
            if args.check_remote:
                remote_spec = importlib.util.spec_from_file_location("remote_fixture", Path(__file__).with_name("check-remote.py"))
                remote_module = importlib.util.module_from_spec(remote_spec)
                remote_spec.loader.exec_module(remote_module)
                remote = remote_module.RemoteFixture(root, state, start, command, done, wait, docker, container_ids)
                document["spec"]["backup"] = {"method": "stop-and-copy", "every": "30m", "destinations": ["backup-b", "backup-c"]}
            initial = apply("vault-1", 0)
            wait(lambda: done(initial), 240)
            assert apply("vault-1", 0) == initial
            current = wait(lambda: status().get("runtime", {}).get("containerID"))
            container_ids.append(current)
            initial_inspect = inspect(current)
            assert initial_inspect["State"]["Running"]
            assert initial_inspect["HostConfig"]["RestartPolicy"] == {"Name": "on-failure", "MaximumRetryCount": 3}
            assert initial_inspect["HostConfig"]["PortBindings"]["80/tcp"][0]["HostIp"] == "127.0.0.1"
            assert "ADMIN_TOKEN=test-admin-secret" in initial_inspect["Config"]["Env"]
            # Register a real Vaultwarden account via its API. This proves the
            # service uses its SQLite data, rather than only serving /alive.
            registration_token = http("/identity/accounts/register/send-verification-email", {"email": "fixture@example.test", "name": "Recovery fixture"})
            http("/identity/accounts/register/finish", {"email": "fixture@example.test", "emailVerificationToken": registration_token, "masterPasswordHash": "fixture-password-hash", "key": "fixture-encrypted-key", "kdf": 0, "kdfIterations": 600000})
            def login():
                form = urllib.parse.urlencode({"grant_type": "password", "username": "fixture@example.test", "password": "fixture-password-hash", "scope": "api offline_access", "client_id": "cli", "deviceType": "8", "deviceIdentifier": "union-integration-fixture", "deviceName": "Integration fixture"}).encode()
                with urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:18080/identity/connect/token", data=form, headers={"Device-Type": "8"}), timeout=10) as response:
                    return json.load(response)["access_token"]
            token = login()
            # Vaultwarden stores client-encrypted fields as opaque strings.
            # These synthetic fields test its authenticated write/read API.
            profile = http("/api/accounts/profile", token=token)
            cipher = http("/api/ciphers", {"encryptedFor": profile["id"], "type": 1, "name": "fixture-encrypted-name", "login": {"username": "fixture-encrypted-user", "password": "fixture-encrypted-password"}, "favorite": False, "reprompt": 0}, token)
            def check_vault():
                entry = http("/api/ciphers/" + cipher["id"], token=login())
                assert entry["name"] == "fixture-encrypted-name" and entry["login"]["password"] == "fixture-encrypted-password"
            data = state / "nepods" / "vault" / "data" / "vault-data"
            def check_account():
                with sqlite3.connect(f"file:{data}/db.sqlite3?mode=ro", uri=True) as db:
                    return db.execute("SELECT count(*) FROM users WHERE email='fixture@example.test'").fetchone()[0] == 1
            assert check_account()
            (data / "attachments").mkdir(exist_ok=True)
            attachment = data / "attachments" / "fixture.bin"
            attachment.write_bytes(b"persistent attachment fixture\x00\xff")
            if args.check_backup:
                payload = b"synthetic encrypted attachment\x00\xff"
                upload = http("/api/ciphers/" + cipher["id"] + "/attachment/v2", {"key": "fixture-encrypted-key", "fileName": "fixture-encrypted-filename", "fileSize": len(payload)}, token)
                boundary = "union-backup-fixture"
                body = (f'--{boundary}\r\nContent-Disposition: form-data; name="data"; filename="fixture.bin"\r\nContent-Type: application/octet-stream\r\n\r\n'.encode() + payload + f"\r\n--{boundary}--\r\n".encode())
                request = urllib.request.Request("http://127.0.0.1:18080/api" + upload["url"], data=body, headers={"Authorization": "Bearer " + token, "Content-Type": "multipart/form-data; boundary=" + boundary, "Device-Type": "8"})
                with urllib.request.urlopen(request, timeout=10) as response:
                    response.read()
                def check_attachment():
                    info = http("/api/ciphers/" + cipher["id"] + "/attachment/" + upload["attachmentId"], token=login())
                    with urllib.request.urlopen(info["url"], timeout=5) as response:
                        assert response.read() == payload
                check_attachment()
                def backup_run(key):
                    return command("backup", "run", "--id", "vault", "--request-id", key, "--expected-generation", str(generation))
                saved = backup_run("backup-1")
                wait(lambda: done(saved))
                assert backup_run("backup-1") == saved
                view = command("operation", "get", "--id", saved["operationID"])
                assert view["backup"]["stagingReady"] and view["backup"]["dataCapturedAt"]
                snapshot = state / view["backup"]["directory"]
                manifest = json.loads((snapshot / "manifest.json").read_text())
                for item in manifest["entries"]:
                    if not item.get("directory"):
                        copied = snapshot / "data" / item["path"]
                        assert hashlib.sha256(copied.read_bytes()).hexdigest() == item["sha256"]
                # Even mode=ro may rewrite SQLite SHM. Inspect a disposable copy,
                # never mutate the sealed source snapshot during verification.
                with tempfile.TemporaryDirectory(prefix="sqlite-check-", dir=root) as check:
                    shutil.copytree(snapshot / "data", Path(check) / "data")
                    with sqlite3.connect(f"file:{check}/data/db.sqlite3?mode=ro", uri=True) as db:
                        assert db.execute("PRAGMA integrity_check").fetchone()[0] == "ok"
                        assert db.execute("SELECT count(*) FROM users WHERE email='fixture@example.test'").fetchone()[0] == 1
                        assert db.execute("SELECT count(*) FROM ciphers WHERE name='fixture-encrypted-name'").fetchone()[0] == 1
                assert (snapshot / "data" / "attachments" / cipher["id"] / upload["attachmentId"]).read_bytes() == payload
                assert inspect(current)["State"]["Running"]
                check_vault()
                check_attachment()
                if args.check_remote:
                    wait(lambda: remote.completed(saved), 420)
                if args.check_restore:
                    def restore_run(key, backup_id=saved["operationID"]):
                        return command("restore", "verify", "--id", "vault", "--backup-operation", backup_id, "--request-id", key, "--expected-generation", str(generation))
                    before_restore = inspect(current)["State"]["StartedAt"]
                    verified = restore_run("restore-1")
                    wait(lambda: done(verified))
                    assert restore_run("restore-1") == verified
                    restored = command("operation", "get", "--id", verified["operationID"])["restore"]
                    assert restored["phase"] == "verified"
                    candidate = restored["containerID"]
                    container_ids.append(candidate)
                    ci = inspect(candidate)
                    assert not ci["State"]["Running"]
                    assert ci["HostConfig"]["NetworkMode"] == "none"
                    assert not ci["HostConfig"].get("PortBindings")
                    assert ci["HostConfig"]["RestartPolicy"]["Name"] == "no"
                    assert all("test-admin-secret" not in env and "ADMIN_TOKEN=" not in env for env in ci["Config"]["Env"])
                    assert Path(ci["Mounts"][0]["Source"]) == state / restored["directory"] / "data"
                    assert inspect(current)["State"]["StartedAt"] == before_restore
                    # Inspect the retained test instance through Docker exec only.
                    # No ports or network are added to make the test convenient.
                    docker("start", candidate)
                    def inside(path, form=None, access=None, binary=False):
                        argv = ["docker", "exec", candidate, "curl", "--noproxy", "*", "--fail", "--silent", "--show-error", "--max-time", "5", "-H", "Device-Type: 8"]
                        if access:
                            argv += ["-H", "Authorization: Bearer " + access]
                        if form:
                            argv += ["--data", urllib.parse.urlencode(form)]
                        argv += ["http://127.0.0.1:80" + path]
                        raw = subprocess.check_output(argv)
                        return raw if binary else json.loads(raw)
                    wait(lambda: subprocess.run(["docker", "exec", candidate, "curl", "--fail", "--silent", "--output", "/dev/null", "http://127.0.0.1:80/alive"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0)
                    restored_token = inside("/identity/connect/token", form={"grant_type": "password", "username": "fixture@example.test", "password": "fixture-password-hash", "scope": "api offline_access", "client_id": "cli", "deviceType": "8", "deviceIdentifier": "union-restore-fixture", "deviceName": "Restore fixture"})["access_token"]
                    record = inside("/api/ciphers/" + cipher["id"], access=restored_token)
                    assert record["name"] == "fixture-encrypted-name"
                    info = inside("/api/ciphers/" + cipher["id"] + "/attachment/" + upload["attachmentId"], access=restored_token)
                    download = urllib.parse.urlsplit(info["url"])
                    assert inside(download.path + "?" + download.query, binary=True) == payload
                    docker("stop", candidate)
                    assert inspect(current)["State"]["StartedAt"] == before_restore
                    check_vault()
                    check_attachment()
                    # Corruption must be rejected before creating a test container.
                    damaged = snapshot / "data" / "attachments" / cipher["id"] / upload["attachmentId"]
                    stat = damaged.stat()
                    original = damaged.read_bytes()
                    damaged.write_bytes(b"corrupted backup fixture")
                    rejected = restore_run("restore-corrupt")
                    wait(lambda: command("operation", "get", "--id", rejected["operationID"])["status"] == "failed")
                    failed_restore = command("operation", "get", "--id", rejected["operationID"])
                    assert failed_restore["restore"]["errorCode"] == "restore_integrity_failed"
                    assert not (state / "restores" / rejected["operationID"]).exists()
                    damaged.write_bytes(original)
                    os.utime(damaged, ns=(stat.st_atime_ns, stat.st_mtime_ns))
                    # Kill a real agent while the isolated candidate is booting.
                    interrupted_restore = restore_run("restore-interrupted")
                    restore_id = interrupted_restore["operationID"]
                    deadline = time.monotonic() + 60
                    while True:
                        ids = docker("ps", "-aq", "--filter", "label=io.uniondeploy.restore=" + restore_id)
                        if ids:
                            service.kill()
                            service.communicate(timeout=10)
                            break
                        assert time.monotonic() < deadline, command("operation", "get", "--id", restore_id)
                        time.sleep(0.02)
                    assert inspect(current)["State"]["Running"]
                    service = start()
                    wait(lambda: command("operation", "get", "--id", restore_id)["status"] == "failed")
                    assert not docker("ps", "-aq", "--filter", "label=io.uniondeploy.restore=" + restore_id)
                    assert not (state / "restores" / restore_id).exists()
                    assert inspect(current)["State"]["StartedAt"] == before_restore
                    check_vault()
                    check_attachment()
                    print("PASS: isolated restore, login/cipher/attachment via exec, corrupt-copy rejection, SIGKILL candidate cleanup, production unchanged", flush=True)
                if args.check_remote:
                    def verify_remote(cid):
                        container_ids.append(cid)
                        ci = inspect(cid)
                        assert not ci["State"]["Running"] and ci["HostConfig"]["NetworkMode"] == "none"
                        before = inspect(current)["State"]["StartedAt"]
                        docker("start", cid)
                        def request(path, form=None, access=None, raw=False):
                            argv = ["docker", "exec", cid, "curl", "--noproxy", "*", "--fail", "--silent", "--max-time", "5", "-H", "Device-Type: 8"]
                            if form:
                                argv += ["--data", urllib.parse.urlencode(form)]
                            if access:
                                argv += ["-H", "Authorization: Bearer " + access]
                            data = subprocess.check_output(argv + ["http://127.0.0.1:80" + path])
                            return data if raw else json.loads(data)
                        wait(lambda: subprocess.run(["docker", "exec", cid, "curl", "--fail", "--silent", "--output", "/dev/null", "http://127.0.0.1:80/alive"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0)
                        token = request("/identity/connect/token", form={"grant_type": "password", "username": "fixture@example.test", "password": "fixture-password-hash", "scope": "api offline_access", "client_id": "cli", "deviceType": "8", "deviceIdentifier": "remote-fixture", "deviceName": "Remote fixture"})["access_token"]
                        assert request("/api/ciphers/" + cipher["id"], access=token)["name"] == "fixture-encrypted-name"
                        info = request("/api/ciphers/" + cipher["id"] + "/attachment/" + upload["attachmentId"], access=token)
                        url = urllib.parse.urlsplit(info["url"])
                        assert request(url.path + "?" + url.query, raw=True) == payload
                        docker("stop", cid)
                        assert inspect(current)["State"]["StartedAt"] == before
                    remote.check(saved, snapshot, backup_run, verify_remote)
                    if args.check_recovery:
                        recovery_spec = importlib.util.spec_from_file_location("recovery_fixture", Path(__file__).with_name("check-recovery.py"))
                        recovery_module = importlib.util.module_from_spec(recovery_spec)
                        recovery_spec.loader.exec_module(recovery_module)
                        service = recovery_module.check(root, state, socket, binary, remote, saved, backup_run, service, start, wait, cipher["id"], upload["attachmentId"], payload)
                # Enough files for a deterministic window to kill the agent
                # while it copies, with no production failure-injection flags.
                interrupted_data = data / "interrupt-fixture"
                interrupted_data.mkdir()
                for index in range(512):
                    (interrupted_data / str(index)).write_bytes(b"x" * (256 * 1024))
                interrupted = backup_run("backup-interrupted")
                wait(lambda: not inspect(current)["State"]["Running"])
                service.kill()
                service.communicate(timeout=10)
                service = start()
                wait(lambda: command("operation", "get", "--id", interrupted["operationID"])["status"] == "failed")
                failed = command("operation", "get", "--id", interrupted["operationID"])
                assert failed["backup"]["errorCode"] == "backup_interrupted" and not failed["backup"]["stagingReady"]
                assert not (state / "staging" / (interrupted["operationID"] + ".partial")).exists()
                assert not (state / "staging" / (interrupted["operationID"] + ".ready")).exists()
                assert inspect(current)["State"]["Running"]
                check_vault()
                check_attachment()
                for item in interrupted_data.iterdir():
                    item.unlink()
                interrupted_data.rmdir()
                print("PASS: backup.run, real Vaultwarden cipher/attachment, manifest hashes, SQLite integrity, idempotency, interrupted-copy cleanup and resume", flush=True)
            if args.check_schedule:
                service, generation, current = remote.check_schedule(document, generation, service, start, status, inspect)
                container_ids.append(current)
            service.kill()
            service.communicate(timeout=10)
            service = start()
            wait(lambda: status().get("runtime", {}).get("health") == "healthy")
            assert inspect(current)["State"]["Running"] and check_account()
            check_vault()
            if daemon:
                # A full Docker shutdown stops its containers. Reconcile must
                # start the same durable container after the daemon returns.
                daemon.terminate()
                daemon.wait(timeout=45)
                service.kill()
                service.communicate(timeout=10)
                daemon = start_daemon()
                service = start()
                wait(lambda: inspect(current)["State"]["Running"])
                wait(lambda: status().get("runtime", {}).get("health") == "healthy")
                check_vault()
            # Drift repair uses the same durable queue; foreign containers survive.
            foreign = docker("create", "--name", "foreign-stage5-fixture", IMAGE)
            container_ids.append(foreign)
            docker("rm", "-f", current)
            replacement = wait(lambda: (s.get("containerID") if (s := status().get("runtime", {})).get("health") == "healthy" and s.get("containerID") != current else None))
            container_ids.append(replacement)
            assert check_account() and attachment.read_bytes() == b"persistent attachment fixture\x00\xff"
            check_vault()
            assert inspect(foreign)["State"]["Status"] == "created"
            document["spec"]["state"] = "suspended"
            stopped = apply("vault-2", generation)
            generation += 1
            wait(lambda: done(stopped))
            cid = docker("ps", "-aq", "--filter", "label=io.uniondeploy.nepod=vault")
            container_ids.append(cid)
            assert not inspect(cid)["State"]["Running"]
            assert inspect(cid)["HostConfig"]["RestartPolicy"]["Name"] == "no"
            document["spec"]["state"] = "running"
            resumed = apply("vault-3", generation)
            generation += 1
            wait(lambda: done(resumed))
            cid = docker("ps", "-aq", "--filter", "label=io.uniondeploy.nepod=vault")
            container_ids.append(cid)
            assert check_account() and attachment.exists()
            check_vault()
            # Remove the container and move its directory aside. The agent must
            # report data loss and must not create an empty replacement directory.
            held = data.with_name("preserved-original")
            data.rename(held)
            docker("rm", "-f", cid)
            wait(lambda: status().get("runtime", {}).get("errorCode") == "data_missing_or_unsafe")
            assert not data.exists()
            assert not docker("ps", "-aq", "--filter", "label=io.uniondeploy.nepod=vault")
            assert (held / "db.sqlite3").is_file()
            service.send_signal(signal.SIGTERM)
            stdout, stderr = service.communicate(timeout=15)
            assert service.returncode == 0 and not stdout and b"test-admin-secret" not in stderr
            print("PASS: digest pull, Vaultwarden account and cipher API, idempotent apply, agent SIGKILL, deleted-container repair, persistent data, suspend/resume, foreign container, missing-data refusal" + (", Docker/agent restart" if args.manage_daemon else ""))
        finally:
            for process in children:
                if process.poll() is None:
                    process.kill()
                process.communicate(timeout=10)
            for cid in container_ids:
                subprocess.run(["docker", "rm", "-f", cid], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            if daemon and daemon.poll() is None:
                daemon.terminate()
                daemon.wait(timeout=45)


if __name__ == "__main__":
    main()
