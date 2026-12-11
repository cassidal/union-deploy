"""Stage 10 fixture, invoked only by check-docker.py's disposable-host guard."""
import base64
import fcntl
import json
import os
from pathlib import Path
import subprocess
import urllib.parse


def check(root, state, socket, binary, remote, first, backup_run, service, start, wait, cipher_id, attachment_id, payload):
    outside = root / "offsite-kit"
    outside.mkdir(mode=0o700)
    def union(*args, good=True, timeout=300):
        p = subprocess.run([str(binary / "union"), *map(str, args)], text=True, capture_output=True, timeout=timeout)
        if (p.returncode == 0) != good:
            for node in remote.nodes.values():
                print("recovery receiver status:", remote.command("status", "--kind", "BackupRepository", "--id", "vault", endpoint=node["endpoint"]), flush=True)
            raise AssertionError((args, p.stdout, p.stderr))
        assert "test-admin-secret" not in p.stdout + p.stderr
        return json.loads(p.stdout) if good else None
    private, public, kit = (outside / name for name in ("private.json", "public.json", "kit.json"))
    union("recovery", "keygen", "--public-key", public, "--private-key", private)
    union("recovery", "export", "--socket", socket, "--id", "vault", "--public-key", public, "--out", kit)
    sealed = kit.read_bytes()
    assert b"fixture-encryption" not in sealed and b"18443" not in sealed and b"backup-b" not in sealed
    union("recovery", "snapshots", "--kit", kit, "--private-key", private, "--destination", "backup-b", "--work-dir", outside / "preflight-list")
    third = backup_run("recovery-third")
    wait(lambda: remote.done(third), 180)
    wait(lambda: remote.completed(third), 180)
    latest = {d["destinationID"]: d["snapshotID"] for d in remote.completed(third)}
    pinned = {d["destinationID"]: d["snapshotID"] for d in remote.completed(first)}
    owner = json.loads(subprocess.check_output(["docker", "inspect", "--format", "{{json .Config.Labels}}", subprocess.check_output(["docker", "ps", "-q", "--filter", "label=io.uniondeploy.nepod=vault"], text=True).strip()], text=True))["io.uniondeploy.owner"]
    for name, node in remote.nodes.items():
        password = outside / (name + "-password")
        password.write_text("fixture-encryption-key-" + name)
        password.chmod(0o600)
        data = node["directory"] / "repositories" / "vault" / "data"
        env = dict(os.environ, RESTIC_PASSWORD=password.read_text())
        repo_id = json.loads(subprocess.check_output(["restic", "--repo", str(data / "vault"), "--json", "cat", "config"], env=env))["id"]
        args = ["repository", "maintain", "--local", "--state-dir", node["directory"], "--id", "vault", "--repository-id", repo_id, "--owner", owner, "--nepod", "vault", "--password-file", password, "--keep-last", "1", "--keep", pinned[name]]
        plan = union(*args)
        assert set(plan["keep"]) == {latest[name], pinned[name]} and len(plan["forget"]) >= 1, plan
        # Kernel-level gate blocks a concurrent administrative command without
        # stopping the agent or replacing the append-only HTTPS receiver.
        with (data / ".maintenance.lock").open("rb") as lock:
            fcntl.flock(lock, fcntl.LOCK_SH | fcntl.LOCK_NB)
            union(*args, "--confirm-plan", plan["digest"], good=False)
        done = union(*args, "--confirm-plan", plan["digest"])
        assert done["completed"]
        union(*args, "--confirm-plan", plan["digest"], good=False)
        snapshots = json.loads(subprocess.check_output(["restic", "--repo", str(data / "vault"), "--json", "snapshots"], env=env))
        assert {s["id"] for s in snapshots} == set(plan["keep"])
        remote.assert_append_only(name, latest[name])
        storage = remote.command("status", "--kind", "BackupRepository", "--id", "vault", endpoint=node["endpoint"])["resource"]["storage"]
        assert storage["freeBytes"] > 0 and storage["usedBytes"] > 0 and storage["maintenance"] == "operator_required", storage
    # Remove A entirely from reach before recovering. No API, state.db, secrets
    # directory, staging or image store is shared with the new Docker daemon.
    service.terminate()
    service.communicate(timeout=20)
    offline = state.with_name("lost-A")
    state.rename(offline)
    dsock = root / "recovery-docker.sock"
    prefix = ["docker", "--host", "unix://" + str(dsock)]
    daemon = None
    try:
        union("recovery", "snapshots", "--kit", kit, "--private-key", private, "--destination", "backup-b", "--work-dir", outside / "offline-list-before-docker")
        # A separate host must not mutate the primary daemon's bridge/routes.
        # Unix API remains reachable; the daemon has no network/registry access.
        env = dict(os.environ, HTTP_PROXY="http://127.0.0.1:9", HTTPS_PROXY="http://127.0.0.1:9", NO_PROXY="")
        with (root / "recovery-dockerd.log").open("wb") as log:
            daemon = subprocess.Popen(["unshare", "--net", "dockerd", "--host=unix://" + str(dsock), "--data-root=" + str(root / "recovery-docker-data"), "--exec-root=" + str(root / "recovery-docker-exec"), "--pidfile=" + str(root / "recovery-docker.pid"), "--storage-driver=vfs", "--containerd-namespace=union-recovery", "--containerd-plugins-namespace=union-recovery-plugins", "--bridge=none", "--iptables=false", "--ip6tables=false", "--ip-forward=false", "--ip-masq=false"], env=env, stdout=log, stderr=log)
        wait(lambda: subprocess.run(prefix + ["info"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0, 60)
        assert not subprocess.check_output(prefix + ["images", "-q"], text=True).strip()
        for name in remote.nodes:
            listed = union("recovery", "snapshots", "--kit", kit, "--private-key", private, "--destination", name, "--work-dir", outside / (name + "-list"))
            assert {s["id"] for s in listed} == {latest[name], pinned[name]}
            work = outside / (name + "-restore")
            result = union("recovery", "restore", "--kit", kit, "--private-key", private, "--destination", name, "--snapshot", latest[name], "--work-dir", work, "--docker-socket", dsock)
            assert result["verified"] and not (work / "state.db").exists()
            assert (work / "secrets" / "admin-token").read_text() == "test-admin-secret"
            cid = result["containerID"]
            inspected = json.loads(subprocess.check_output(prefix + ["inspect", cid]))[0]
            assert not inspected["State"]["Running"] and inspected["HostConfig"]["NetworkMode"] == "none" and not inspected["HostConfig"]["PortBindings"]
            assert inspected["Config"]["Image"] == result["imageID"]
            subprocess.check_call(prefix + ["start", cid], stdout=subprocess.DEVNULL)
            def inside(path, form=None, token=None, binary=False):
                cmd = prefix + ["exec", cid, "curl", "--noproxy", "*", "--fail", "--silent", "--show-error", "--max-time", "5", "-H", "Device-Type: 8"]
                if form:
                    cmd += ["--data", urllib.parse.urlencode(form)]
                if token:
                    cmd += ["-H", "Authorization: Bearer " + token]
                raw = subprocess.check_output(cmd + ["http://127.0.0.1:80" + path])
                return raw if binary else json.loads(raw)
            wait(lambda: subprocess.run(prefix + ["exec", cid, "curl", "--fail", "--silent", "--output", "/dev/null", "http://127.0.0.1:80/alive"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0)
            token = inside("/identity/connect/token", form={"grant_type": "password", "username": "fixture@example.test", "password": "fixture-password-hash", "scope": "api offline_access", "client_id": "cli", "deviceType": "8", "deviceIdentifier": "offline-recovery", "deviceName": "Recovery fixture"})["access_token"]
            assert inside("/api/ciphers/" + cipher_id, token=token)["name"] == "fixture-encrypted-name"
            info = inside("/api/ciphers/" + cipher_id + "/attachment/" + attachment_id, token=token)
            url = urllib.parse.urlsplit(info["url"])
            assert inside(url.path + "?" + url.query, binary=True) == payload
            subprocess.check_call(prefix + ["rm", "-f", cid], stdout=subprocess.DEVNULL)
            union("recovery", "restore", "--kit", kit, "--private-key", private, "--destination", name, "--snapshot", latest[name], "--work-dir", work, "--docker-socket", dsock, good=False)
        print("PASS: recipient-encrypted kit, lost A/state.db, empty Docker with unreachable registry, independent B/C login/cipher/attachment recovery, exact retention/pins, stale-plan refusal, maintenance exclusion, append-only and space status", flush=True)
    finally:
        if daemon is not None:
            daemon.terminate()
            daemon.wait(timeout=30)
        offline.rename(state)
    return start()
