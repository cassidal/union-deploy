"""Stage 8 scenario; called only from the disposable Docker fixture."""
import base64
import json
import ssl
import subprocess
import urllib.request
import urllib.error


class RemoteFixture:
    def __init__(self, root, state, start, command, done, wait, docker, containers):
        self.root, self.state = root, state
        self.start, self.command, self.done, self.wait, self.docker = start, command, done, wait, docker
        self.containers = containers
        self.nodes = {}
        for name, port in (("backup-b", 18443), ("backup-c", 19443)):
            directory = root / name
            directory.mkdir(mode=0o700)
            endpoint = root / (name + ".sock")
            service = start(directory, endpoint)
            secrets = directory / "secrets"
            subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "2", "-subj", "/CN=localhost", "-addext", "subjectAltName=IP:127.0.0.1,DNS:localhost", "-keyout", str(secrets / "key"), "-out", str(secrets / "cert")], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            # Synthetic fixture credentials only, deliberately unrelated to real accounts.
            (secrets / "auth").write_text("writer:$2a$04$U7NTbgo/KyebKuHLhruXQOuVpRzGAKorZrTv6Zrc9wnXNdDY341wy\n")
            for item in secrets.iterdir():
                item.chmod(0o600)
            repo = {"apiVersion": "union/v1", "kind": "BackupRepository", "metadata": {"id": "vault"}, "spec": {"listen": f"127.0.0.1:{port}", "quotaBytes": 1 << 30, "appendOnly": True, "tlsCertSecret": "cert", "tlsKeySecret": "key", "htpasswdSecret": "auth"}}
            op = command("apply", "--file", "-", "--request-id", "repository", "--expected-generation", "0", input=json.dumps(repo), endpoint=endpoint)
            wait(lambda: done(op, endpoint=endpoint), 240)
            def container():
                return command("status", "--kind", "BackupRepository", "--id", "vault", endpoint=endpoint)["resource"].get("runtime", {}).get("containerID")
            cid = wait(container)
            containers.append(cid)
            values = {"ca": (secrets / "cert").read_bytes(), "user": b"writer", "password": b"fixture-http-password", "key": ("fixture-encryption-key-" + name).encode()}
            for suffix, value in values.items():
                path = state / "secrets" / (name + "-" + suffix)
                path.write_bytes(value)
                path.chmod(0o600)
            destination = {"apiVersion": "union/v1", "kind": "BackupDestination", "metadata": {"id": name}, "spec": {"url": f"https://127.0.0.1:{port}/vault", "caCertSecret": name + "-ca", "usernameSecret": name + "-user", "passwordSecret": name + "-password", "repositoryKeySecret": name + "-key"}}
            op = self.apply(destination, "destination-" + name)
            wait(lambda: done(op), 90)
            self.nodes[name] = {"directory": directory, "endpoint": endpoint, "service": service, "container": cid, "document": destination}

    def apply(self, document, request):
        return self.command("apply", "--file", "-", "--request-id", request, "--expected-generation", "0", input=json.dumps(document))

    def deliveries(self, backup):
        return self.command("operation", "get", "--id", backup["operationID"])["backup"].get("deliveries", [])

    def completed(self, backup):
        deliveries = self.deliveries(backup)
        complete = {d["destinationID"]: d for d in deliveries if d["status"] == "completed"}
        return list(complete.values()) if set(complete) == set(self.nodes) else None

    def check(self, saved, snapshot, backup_run, verify_instance):
        deliveries = self.wait(lambda: self.completed(saved), 180)
        # Recreate B's container: the restic repository must remain on its bind mount.
        node = self.nodes["backup-b"]
        old = node["container"]
        self.docker("rm", "-f", old)
        def replacement():
            runtime = self.command("status", "--kind", "BackupRepository", "--id", "vault", endpoint=node["endpoint"])["resource"].get("runtime", {})
            return runtime.get("containerID") if runtime.get("health") == "healthy" and runtime.get("containerID") != old else None
        node["container"] = self.wait(replacement)
        self.containers.append(node["container"])
        offline = snapshot.with_suffix(".offline")
        snapshot.rename(offline)
        try:
            for delivery in deliveries:
                name = delivery["destinationID"]
                op = self.command("restore", "verify", "--id", "vault", "--destination", name, "--destination-generation", "1", "--snapshot", delivery["snapshotID"], "--expected-generation", "1", "--request-id", "remote-restore-" + name)
                self.wait(lambda: self.done(op), 180)
                result = self.command("operation", "get", "--id", op["operationID"])["restore"]
                assert result["phase"] == "verified"
                verify_instance(result["containerID"])
                self.assert_append_only(name, delivery["snapshotID"])
        finally:
            offline.rename(snapshot)
        # TLS trust and HTTP auth failures must settle without initializing a repo.
        for suffix, field, reference in (("ca", "caCertSecret", "backup-c-ca"), ("auth", "passwordSecret", "wrong-password")):
            path = self.state / "secrets" / "wrong-password"
            path.write_text("incorrect-fixture-password")
            path.chmod(0o600)
            doc = json.loads(json.dumps(node["document"]))
            doc["metadata"]["id"] = "invalid-" + suffix
            doc["spec"][field] = reference
            rejected = self.apply(doc, "reject-" + suffix)
            self.wait(lambda: self.command("operation", "get", "--id", rejected["operationID"])["status"] == "failed", 90)
        # B is unavailable while C and the local backup still succeed.
        node["service"].terminate()
        node["service"].communicate(timeout=20)
        self.docker("stop", node["container"])
        second = backup_run("backup-b-offline")
        self.wait(lambda: self.done(second))
        def partial():
            ds = self.deliveries(second)
            return ds if len(ds) == 2 and {d["destinationID"]: d["status"] for d in ds} == {"backup-b": "failed", "backup-c": "completed"} else None
        ds = self.wait(partial, 180)
        node["service"] = self.start(node["directory"], node["endpoint"])
        self.wait(lambda: self.command("status", "--kind", "BackupRepository", "--id", "vault", endpoint=node["endpoint"])["resource"].get("runtime", {}).get("health") == "healthy")
        self.wait(lambda: any(d["destinationID"] == "backup-b" and d["status"] == "completed" for d in self.deliveries(second)), 240)
        for name in ("backup-c",):
            retry = self.command("backup", "deliver", "--id", name, "--backup-operation", second["operationID"], "--expected-generation", "1", "--request-id", "retry-" + name)
            self.wait(lambda: self.done(retry), 180)
            result = self.command("operation", "get", "--id", retry["operationID"])["delivery"]
            if name == "backup-c":
                assert result["snapshotID"] == next(d["snapshotID"] for d in ds if d["destinationID"] == name)
        print("PASS: three agents, encrypted B/C delivery, independent remote restores with login/cipher/attachment, repository recreation, append-only, bad TLS/auth, B outage and independent retry", flush=True)

    def assert_append_only(self, name, snapshot_id):
        doc = self.nodes[name]["document"]["spec"]
        context = ssl.create_default_context(cafile=str(self.state / "secrets" / doc["caCertSecret"]))
        authorization = "Basic " + base64.b64encode(b"writer:fixture-http-password").decode()
        for method, path in (("DELETE", "/snapshots/" + snapshot_id), ("POST", "/snapshots/" + snapshot_id), ("POST", "/config"), ("POST", "/extra/?create=true")):
            request = urllib.request.Request(doc["url"] + path, data=b"replacement" if method == "POST" else None, method=method, headers={"Authorization": authorization})
            try:
                urllib.request.urlopen(request, context=context, timeout=10)
                raise AssertionError((method, path, "unexpected success"))
            except urllib.error.HTTPError as error:
                assert error.code in (403, 404), (method, path, error.code)

    def check_schedule(self, document, generation, service, start, status, inspect):
        # The only configuration change is the supported one-minute interval.
        document["spec"]["backup"]["every"] = "1m"
        op = self.command("apply", "--file", "-", "--request-id", "enable-schedule", "--expected-generation", str(generation), input=json.dumps(document))
        generation += 1
        self.wait(lambda: self.done(op))
        current = self.wait(lambda: (v.get("containerID") if (v := status().get("runtime", {})).get("generation") == generation and v.get("health") == "healthy" else None))
        self.containers.append(current)
        service.kill()
        service.communicate(timeout=20)
        service = start(extra=("--staging-max-copies", "2", "--staging-max-bytes", str(1 << 30)))
        b = self.nodes["backup-b"]
        b["service"].terminate()
        b["service"].communicate(timeout=20)
        self.docker("stop", b["container"])
        def scheduled(after=None):
            value = status().get("schedule", {}).get("lastOperationID")
            return value if value and value != after else None
        first_id = self.wait(scheduled, 100)
        first = {"operationID": first_id}
        self.wait(lambda: self.done(first))
        self.wait(lambda: any(d["destinationID"] == "backup-c" and d["status"] == "completed" for d in self.deliveries(first)), 60)
        second_id = self.wait(lambda: scheduled(first_id), 100)
        second = {"operationID": second_id}
        self.wait(lambda: self.done(second))
        self.wait(lambda: any(d["destinationID"] == "backup-c" and d["status"] == "completed" for d in self.deliveries(second)), 60)
        def full():
            value = self.command("status", "--kind", "Nepod", "--id", "vault")
            staging = value["staging"]
            return value if staging["copies"] == 2 and staging.get("errorCode") == "staging_limit" else None
        report = self.wait(full, 30)
        assert report["staging"]["bytes"] <= 1 << 30
        assert any(p["destinationID"] == "backup-b" and not p["fresh"] for p in report["resource"]["protection"])
        assert inspect(current)["State"]["Running"]
        # A restart while at capacity must retain both undelivered sources and
        # retry budgets. No backup.run or backup.deliver is issued in this test.
        before = {p.name for p in (self.state / "staging").iterdir()}
        service.kill()
        service.communicate(timeout=20)
        service = start(extra=("--staging-max-copies", "2", "--staging-max-bytes", str(1 << 30)))
        self.wait(full, 30)
        assert {p.name for p in (self.state / "staging").iterdir()} == before
        b["service"] = self.start(b["directory"], b["endpoint"])
        self.wait(lambda: self.command("status", "--kind", "BackupRepository", "--id", "vault", endpoint=b["endpoint"])["resource"].get("runtime", {}).get("health") == "healthy")
        for saved in (first, second):
            self.wait(lambda: any(d["destinationID"] == "backup-b" and d["status"] == "completed" for d in self.deliveries(saved)), 240)
            ds = self.deliveries(saved)
            assert len([d for d in ds if d["destinationID"] == "backup-c"]) == 1
            assert len([d for d in ds if d["destinationID"] == "backup-b"]) <= 5
        def reclaimed():
            for source in (first_id, second_id):
                if self.command("operation", "get", "--id", source)["backup"].get("stagingState") == "deleted":
                    return source
            return None
        reclaimed_id = self.wait(reclaimed, 45)
        assert not (self.state / "staging" / (reclaimed_id + ".ready")).exists()
        # Restore the long interval before the older Docker lifecycle checks.
        document["spec"]["backup"]["every"] = "30m"
        op = self.command("apply", "--file", "-", "--request-id", "restore-long-interval", "--expected-generation", str(generation), input=json.dumps(document))
        generation += 1
        self.wait(lambda: self.done(op))
        current = self.wait(lambda: (v.get("containerID") if (v := status().get("runtime", {})).get("generation") == generation and v.get("health") == "healthy" else None))
        print("PASS: autonomous minute schedule, independent C delivery, retained undelivered staging at count limit, freshness warning, agent SIGKILL, automatic B retries and safe GC", flush=True)
        return service, generation, current
