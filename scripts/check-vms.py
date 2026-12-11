#!/usr/bin/env python3
"""Destructive release acceptance ONLY in a dedicated, self-created Lima home.

No host directory mounts, production keys, cloud accounts or existing VMs.
The controller keeps progress and measured timings outside the guest disks.
"""
import argparse
import concurrent.futures
import hashlib
import json
import os
from pathlib import Path
from string import Template
import subprocess
import threading
import time

ROOT = Path(__file__).resolve().parents[1]
IMAGE = json.loads((ROOT / 'toolchain.lock.json').read_text())['runtime']['vaultwardenImage']
SOCKET = '/run/union-agent/agent.sock'
STATE = '/var/lib/union-agent'

# Pin each Canonical minimal cloud image independently.
UBUNTU_IMAGES = {
    '24.04': ('noble', '6e971c7935c62c8ea7796b085e4ea038e2301a067f8c853e154133f8df192c85'),
    '26.04': ('resolute', '2ad6ef5430ff0cd53fbd490e56e83294587412c9caae3310095b3a37fe7736c2'),
}


class Lab:
    def __init__(self, home, bundle, image=None, ubuntu="24.04"):
        self.ubuntu = ubuntu
        self.home = home.resolve()
        self.bundle = bundle.resolve()
        self.image = image.resolve() if image else None
        if len(str(self.home)) > 45:
            raise ValueError('use a short private lab directory: Unix sockets have a path limit')
        self.env = dict(os.environ, LIMA_HOME=str(self.home))
        self.report = {'formatVersion': 1, 'environment': {'provider': 'Lima/VZ', 'os': 'Ubuntu ' + ubuntu, 'architecture': 'arm64', 'independentGuestDisks': True, 'sharedPhysicalHost': True}, 'checks': [], 'releaseGate': 'not_evaluated'}
        self.start_lock = threading.Lock()
        self.generation = 1
        self.sequence = 0

    def run(self, argv, *, input=None, timeout=600, check=True):
        p = subprocess.run(argv, input=input, capture_output=True, timeout=timeout, env=self.env)
        if check and p.returncode:
            if self.home.exists():
                diagnostic=self.home/'last-command-error.txt'
                diagnostic.write_bytes(p.stdout+b'\n'+p.stderr);diagnostic.chmod(0o600)
            # Test credentials are synthetic, but avoid printing input or arbitrary guest output.
            raise RuntimeError(f'command failed ({p.returncode}): {argv[:4]}')
        return p

    def lima(self, *args, **kw):
        return self.run(['limactl', '--tty=false', *map(str, args)], **kw)

    def guest(self, node, *args, **kw):
        return self.lima('shell', node, 'sudo', '--', *args, **kw)

    def shell(self, node, script, **kw):
        return self.guest(node, '/bin/bash', '-se', input=script.encode(), **kw)

    def copy(self, node, source, destination):
        self.lima('copy', str(source), f'{node}:/tmp/union-transfer', timeout=300)
        self.guest(node, 'install', '-m', '0600', '/tmp/union-transfer', destination)
        self.guest(node, 'rm', '/tmp/union-transfer')

    def write(self, node, path, data):
        if isinstance(data, str):
            data = data.encode()
        script = f"import os; p={path!r}; f=open(p,'wb'); os.chmod(p,0o600); f.write(__import__('sys').stdin.buffer.read()); f.flush(); os.fsync(f.fileno())"
        self.guest(node, 'python3', '-c', script, input=data)

    def wait(self, fn, timeout=300):
        end = time.monotonic() + timeout
        while time.monotonic() < end:
            try:
                value = fn()
                if value:
                    return value
            except (RuntimeError, subprocess.TimeoutExpired):
                pass
            time.sleep(1)
        raise AssertionError('condition timed out')

    def cli(self, node, *args, good=True, document=None):
        p = self.guest(node, '/usr/local/bin/union', *args, '--socket', SOCKET,
                       input=json.dumps(document).encode() if document is not None else None, check=False, timeout=35)
        try:
            response=json.loads(p.stdout)
        except json.JSONDecodeError:
            if p.returncode: raise RuntimeError('test agent transport unavailable')
            raise
        if response.get('error',{}).get('code')=='unavailable':
            raise RuntimeError('test agent API is not ready')
        if (p.returncode == 0) != good:
            raise AssertionError(f'unexpected CLI result on {node}: {args[:2]} {p.returncode} {response.get("error",{}).get("code")}')
        assert b'test-admin-secret' not in p.stdout + p.stderr
        return response

    def op(self, node, accepted):
        return self.cli(node, 'operation', 'get', '--id', accepted['operationID'])['result']

    def done(self, node, accepted, failed=False):
        value = self.op(node, accepted)
        if value['status'] in ('completed', 'failed', 'superseded', 'partial'):
            assert (value['status'] == 'completed') != failed, value.get('errorCode')
            return value
        assert value.get('execution', {}).get('phase') != 'blocked', value.get('execution', {}).get('errorCode')
        return None

    def apply(self, node, doc, expected=0, request=None, good=True):
        self.sequence += 1
        return self.cli(node, 'apply', '--file', '-', '--request-id', request or f'apply-{self.sequence}', '--expected-generation', str(expected), document=doc, good=good)

    def status(self, node='a', kind='Nepod', id='vault'):
        return self.cli(node, 'status', '--kind', kind, '--id', id)['result']

    def backup(self, request=None):
        self.sequence += 1
        return self.cli('a', 'backup', 'run', '--id', 'vault', '--expected-generation', str(self.generation), '--request-id', request or f'backup-{self.sequence}')['result']

    def deliveries(self, accepted):
        return self.op('a', accepted)['backup'].get('deliveries', [])

    def delivered(self, accepted, destinations=('b', 'c')):
        ds = {v['destinationID']: v for v in self.deliveries(accepted) if v['status'] == 'completed'}
        return ds if all('backup-' + n in ds for n in destinations) else None

    def healthy(self, node='a'):
        return self.status(node)['resource'].get('runtime', {}).get('health') == 'healthy'

    def application(self, node='a', container=None):
        args = ['python3', '/root/union-test/vault.py', 'check']
        if container:
            args += ['--container', container]
        value = json.loads(self.guest(node, *args).stdout)
        assert all(value.values())
        return value

    def save_report(self):
        (self.home / 'report.json').write_text(json.dumps(self.report, indent=2) + '\n')

    def check(self, name, fn):
        start = time.monotonic()
        print('RUN: ' + name, flush=True)
        entry = {'name': name, 'startedAt': time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())}
        self.report['checks'].append(entry)
        self.save_report()
        try:
            detail = fn()
            entry.update(status='passed', seconds=round(time.monotonic()-start, 3))
            if detail is not None:
                entry['evidence'] = detail
            print('PASS: ' + name, flush=True)
        except Exception as error:
            entry.update(status='failed', seconds=round(time.monotonic()-start, 3), errorType=type(error).__name__)
            raise
        finally:
            self.save_report()

    def prepare_node(self, node):
        # Lima initializes shared SSH keys and the user-v2 network on first boot.
        with self.start_lock:
            names = [json.loads(line)['name'] for line in self.lima('list', '--json').stdout.splitlines() if line.strip()]
            if node not in names:
                self.lima('start', '--name=' + node, '--timeout=12m', self.home / 'template.yaml', timeout=900)
            else:
                self.lima('start', node, '--timeout=5m', timeout=360)
        os_release = self.shell(node, '. /etc/os-release\nprintf "%s %s" "$ID" "$VERSION_ID"').stdout.decode()
        if os_release != 'ubuntu ' + self.ubuntu:
            raise RuntimeError(f'unexpected guest OS on {node}: {os_release}')
        self.guest(node, 'install', '-d', '-m', '0700', '/root/union-test')
        self.guest(node, 'touch', '/etc/union-disposable-vm')
        self.copy(node, ROOT / 'deploy/testing/vm/bootstrap.sh', '/root/union-test/bootstrap.sh')
        self.copy(node, ROOT / 'deploy/testing/vm/vault.py', '/root/union-test/vault.py')
        self.copy(node, ROOT / 'deploy/testing/vm/crash.py', '/root/union-test/crash.py')
        self.copy(node, ROOT / 'deploy/testing/vm/probe.py', '/root/union-test/probe.py')
        installed = self.guest(node, 'test', '-f', '/root/union-test/bootstrap-done', check=False).returncode == 0
        if not installed:
            self.guest(node, '/bin/sh', '/root/union-test/bootstrap.sh', timeout=1200)
            self.guest(node, 'touch', '/root/union-test/bootstrap-done')
        self.copy(node, self.bundle, '/root/union-test/release.tar.gz')
        self.shell(node, "mkdir -p /root/union-test/release\ntar -xzf /root/union-test/release.tar.gz -C /root/union-test/release\n/root/union-test/release/install-agent.sh --start\n", timeout=120)
        self.wait(lambda: self.cli(node, 'capabilities')['result']['runtimeEnabled'])
        # Pinned Docker and release binary identities are recorded per independent guest.
        version = self.guest(node, 'docker', 'version', '--format', '{{json .Server}}').stdout
        assert json.loads(version)['Version'] == '29.9.2'
        return {'node': node, 'osRelease': os_release, 'guestDiskInode':(self.home/node/'disk').stat().st_ino, 'docker': json.loads(version), 'kernel': self.guest(node, 'uname', '-r').stdout.decode().strip(),
                'bootID': self.guest(node, 'cat', '/proc/sys/kernel/random/boot_id').stdout.decode().strip(),
                'rootFilesystem': self.guest(node, 'findmnt', '-no', 'SOURCE,UUID,FSTYPE', '/').stdout.decode().strip()}

    def prepare(self):
        self.home.mkdir(mode=0o700, parents=True, exist_ok=True)
        if self.home.stat().st_mode & 0o077:
            raise RuntimeError('Lima home must be private (0700)')
        prior=self.home/'report.json'
        if prior.exists() and json.loads(prior.read_text()).get('checks'):
            raise RuntimeError('refusing to overwrite prior test evidence')
        marker = self.home / 'union-disposable-lab'
        if not marker.exists():
            if any(self.home.iterdir()):
                raise RuntimeError('refusing to adopt a nonempty unmarked Lima home')
            marker.write_text('union-stage12-v1\n')
        assert marker.read_text() == 'union-stage12-v1\n'
        codename, digest = UBUNTU_IMAGES[self.ubuntu]
        location = f'https://cloud-images.ubuntu.com/minimal/releases/{codename}/release/ubuntu-{self.ubuntu}-minimal-cloudimg-arm64.img'
        if self.image:
            with self.image.open('rb') as image_file:
                if hashlib.file_digest(image_file, 'sha256').hexdigest() != digest:
                    raise ValueError('local Ubuntu image SHA256 mismatch')
            location = str(self.image)
        template = Template((ROOT/'deploy/testing/vm/ubuntu-arm64.yaml').read_text())
        (self.home/'template.yaml').write_text(template.substitute(location=json.dumps(location), digest=digest))
        self.report['environment']['imageSHA256'] = digest
        self.report['environment']['lima'] = self.lima('--version').stdout.decode().strip()
        self.report['environment']['bundleSHA256'] = hashlib.file_digest(self.bundle.open('rb'), 'sha256').hexdigest()
        # Bootstrap apt/image setup can be concurrent; all actual faults are sequential.
        with concurrent.futures.ThreadPoolExecutor(max_workers=3) as pool:
            self.report['environment']['nodes'] = list(pool.map(self.prepare_node, ('a', 'b', 'c')))
        self.save_report()

    def setup(self):
        for node in ('b', 'c'):
            host = 'lima-' + node + '.internal'
            self.shell(node, f"""openssl req -x509 -newkey rsa:2048 -nodes -days 3 -subj /CN={host} -addext subjectAltName=DNS:{host} -keyout {STATE}/secrets/key -out {STATE}/secrets/cert 2>/dev/null
chmod 600 {STATE}/secrets/key {STATE}/secrets/cert
""")
            self.write(node, STATE + '/secrets/auth', 'writer:$2a$04$U7NTbgo/KyebKuHLhruXQOuVpRzGAKorZrTv6Zrc9wnXNdDY341wy\n')
            repo = {'apiVersion': 'union/v1', 'kind': 'BackupRepository', 'metadata': {'id': 'vault'}, 'spec': {'listen': '0.0.0.0:8443', 'quotaBytes': 1 << 30, 'appendOnly': True, 'tlsCertSecret': 'cert', 'tlsKeySecret': 'key', 'htpasswdSecret': 'auth'}}
            op = self.apply(node, repo, request='repository')['result']; self.wait(lambda: self.done(node, op))
            cert = self.guest(node, 'cat', STATE + '/secrets/cert').stdout
            for suffix, val in {'ca': cert, 'user': 'writer', 'password': 'fixture-http-password', 'key': 'fixture-encryption-key-' + node}.items():
                self.write('a', STATE + '/secrets/backup-' + node + '-' + suffix, val)
            dest = {'apiVersion': 'union/v1', 'kind': 'BackupDestination', 'metadata': {'id': 'backup-' + node}, 'spec': {'url': 'https://' + host + ':8443/vault', 'caCertSecret': 'backup-' + node + '-ca', 'usernameSecret': 'backup-' + node + '-user', 'passwordSecret': 'backup-' + node + '-password', 'repositoryKeySecret': 'backup-' + node + '-key'}}
            op = self.apply('a', dest, request='destination-' + node)['result']; self.wait(lambda: self.done('a', op))
        self.write('a', STATE + '/secrets/admin-token', 'test-admin-secret')
        self.doc = {'apiVersion': 'union/v1', 'kind': 'Nepod', 'metadata': {'id': 'vault'}, 'spec': {'state': 'running', 'container': {'image': IMAGE, 'mounts': [{'data': 'vault-data', 'target': '/data'}], 'ports': [{'hostIP': '127.0.0.1', 'hostPort': 18080, 'containerPort': 80}], 'environment': {'DOMAIN': 'http://127.0.0.1:18080', 'SIGNUPS_ALLOWED': 'true'}, 'secrets': {'ADMIN_TOKEN': 'admin-token'}, 'healthcheck': {'type': 'http', 'url': 'http://127.0.0.1:18080/alive', 'timeout': '2s'}}, 'data': [{'id': 'vault-data'}], 'backup': {'method': 'stop-and-copy', 'every': '30m', 'destinations': ['backup-b', 'backup-c']}}}
        self.guest('a', 'docker', 'pull', IMAGE, timeout=900)
        accepted = self.apply('a', self.doc, request='vault-initial')['result']
        self.wait(lambda: self.done('a', accepted));self.wait(self.healthy)
        assert self.apply('a', self.doc, request='vault-initial')['result'] == accepted
        conflict = self.apply('a', self.doc, request='stale-generation', good=False)
        assert conflict['error']['code'] == 'generation_conflict'
        self.guest('a', 'python3', '/root/union-test/vault.py', 'seed')
        self.fixture = self.guest('a', 'cat', '/root/union-test/fixture.json').stdout
        self.shell('a', "rm -f /root/union-test/probe-ready /root/union-test/probe-stop\nnohup python3 /root/union-test/probe.py >/root/union-test/probe.json 2>/root/union-test/probe-error </dev/null &\n")
        self.wait(lambda:self.guest('a','test','-f','/root/union-test/probe-ready',check=False).returncode==0)
        started=time.monotonic()
        self.first = self.backup('first-backup')
        self.wait(lambda: self.done('a', self.first)); self.snapshots = self.wait(lambda: self.delivered(self.first), 600)
        self.application()
        self.guest('a','touch','/root/union-test/probe-stop')
        def probe():
            raw=self.guest('a','cat','/root/union-test/probe.json').stdout
            return json.loads(raw) if raw else None
        observation=self.wait(probe)
        return {'destinations': sorted(self.snapshots), 'data': 'login_cipher_attachment','backupAndBothDeliveriesSeconds':round(time.monotonic()-started,3),'availabilityProbe':observation}

    def install_check(self):
        before=self.status()['resource']['generation']
        owner=self.guest('a','python3','-c',"import sqlite3; print(sqlite3.connect('file:/var/lib/union-agent/state.db?mode=ro',uri=True).execute('SELECT owner FROM runtime_identity').fetchone()[0])").stdout
        self.shell('a',"cp -a /root/union-test/release /root/union-test/corrupt-release\nprintf bad >> /root/union-test/corrupt-release/bin/union\n")
        rejected=self.guest('a','/root/union-test/corrupt-release/install-agent.sh','--start',check=False)
        assert rejected.returncode!=0
        self.application()
        self.guest('a','/root/union-test/release/install-agent.sh','--start')
        self.wait(self.healthy);self.wait(self.application)
        after=self.guest('a','python3','-c',"import sqlite3; print(sqlite3.connect('file:/var/lib/union-agent/state.db?mode=ro',uri=True).execute('SELECT owner FROM runtime_identity').fetchone()[0])").stdout
        assert owner==after and self.status()['resource']['generation']==before
        return {'tamperedBundleRejectedBeforeInstallation':True,'sameVersionReinstallPreservesOwnerGenerationAndVault':True}

    def independent_restore(self):
        results = {}
        for node in ('b', 'c'):
            ds = self.snapshots['backup-' + node]
            op = self.cli('a', 'restore', 'verify', '--id', 'vault', '--destination', 'backup-' + node, '--destination-generation', '1', '--snapshot', ds['snapshotID'], '--expected-generation', str(self.generation), '--request-id', 'verify-' + node)['result']
            start = time.monotonic();value = self.wait(lambda: self.done('a', op), 600)
            cid = value['restore']['containerID']
            self.guest('a', 'docker', 'start', cid)
            self.wait(lambda: self.application(container=cid))
            self.guest('a', 'docker', 'stop', cid)
            results[node] = {'seconds': round(time.monotonic()-start, 3), 'loginCipherAttachment': True}
        return results

    def reboot_receiver(self):
        before = self.guest('b', 'cat', '/proc/sys/kernel/random/boot_id').stdout
        self.guest('b', 'reboot', '-f', check=False)
        self.wait(lambda: self.guest('b', 'cat', '/proc/sys/kernel/random/boot_id', timeout=10).stdout != before, 180)
        self.wait(lambda: self.status('b', 'BackupRepository')['resource'].get('runtime', {}).get('health') == 'healthy')
        return {'bootChanged': True, 'repositoryHealthy': True}

    def block(self, node, enabled):
        action = '-I' if enabled else '-D'
        # Drop only A -> this repository; SSH and the other destination are unaffected.
        self.shell('a', f"ip=$(getent ahostsv4 lima-{node}.internal | awk 'NR==1 {{print $1}}')\ntest -n \"$ip\"\niptables {action} OUTPUT -d \"$ip\" -p tcp --dport 8443 -j REJECT\n")

    def single_outage(self):
        self.block('b', True)
        try:
            saved = self.backup();self.wait(lambda: self.done('a', saved))
            self.wait(lambda: self.delivered(saved, ('c',)), 180)
            self.wait(lambda: any(d['destinationID']=='backup-b' and d['status']=='failed' for d in self.deliveries(saved)), 180)
            self.application()
        finally:
            self.block('b', False)
        self.wait(lambda: self.delivered(saved), 360)
        return {'cIndependent': True, 'bAutomaticRetry': True}

    def source_space(self):
        # Reclaim only fully delivered staging through the real GC before mounting
        # a small independent test filesystem; never hide live/pinned sources.
        self.shell('a',"sed -i 's/--staging-max-copies 2/--staging-max-copies 1/' /etc/systemd/system/union-agent.service.d/staging.conf\nsystemctl daemon-reload\nsystemctl restart union-agent\n")
        self.wait(lambda:(self.status().get('staging') or {}).get('copies')==0)
        self.shell('a',"sed -i 's/--staging-max-copies 1/--staging-max-copies 2/' /etc/systemd/system/union-agent.service.d/staging.conf\nsystemctl daemon-reload\n")
        current=self.status()['resource']['runtime']['containerID']
        before=json.loads(self.guest('a','docker','inspect',current).stdout)[0]['State']['StartedAt']
        self.shell('a',f"systemctl stop union-agent\nmv {STATE}/staging {STATE}/staging-saved\nmkdir -m 700 {STATE}/staging\nmount -t tmpfs -o size=32m,mode=0700 union-test-staging {STATE}/staging\nsystemctl start union-agent\n")
        try:
            self.wait(self.healthy)
            op=self.backup()
            value=self.wait(lambda:self.done('a',op,failed=True))
            assert not value['backup']['stagingReady']
            assert value['backup']['errorCode'] in ('backup_insufficient_space','staging_insufficient_space'),value['backup']['errorCode']
            after=json.loads(self.guest('a','docker','inspect',current).stdout)[0]['State']['StartedAt']
            assert before==after
            self.application()
        finally:
            self.shell('a',f"systemctl stop union-agent\numount {STATE}/staging\nrmdir {STATE}/staging\nmv {STATE}/staging-saved {STATE}/staging\nsystemctl start union-agent\n")
        self.wait(self.healthy)
        return {'stagingFilesystemBytes':32<<20,'backupRejectedBeforeStop':True,'activeDataPreserved':True}

    def crash_copy(self, action):
        # Enough files for the guest-side 2ms watcher to freeze before publication.
        self.shell('a', f"""python3 - <<'PY'
from pathlib import Path
p=Path('{STATE}/nepods/vault/data/vault-data/interrupt-fixture');p.mkdir(exist_ok=True)
for i in range(512): (p/str(i)).write_bytes(b'x'*(256*1024))
PY
rm -f /root/union-test/watch-ready /root/union-test/crash-evidence.json
nohup python3 /root/union-test/crash.py {action} >/root/union-test/watcher.log 2>&1 </dev/null &
""")
        self.wait(lambda: self.guest('a', 'test', '-f', '/root/union-test/watch-ready', check=False).returncode == 0)
        before = self.guest('a', 'cat', '/proc/sys/kernel/random/boot_id').stdout
        op = self.backup()
        if action == 'reboot':
            self.wait(lambda: self.guest('a', 'cat', '/proc/sys/kernel/random/boot_id', timeout=10).stdout != before, 180)
        value = self.wait(lambda: self.done('a', op, failed=True), 300)
        assert value['backup']['errorCode']=='backup_interrupted' and not value['backup']['stagingReady']
        evidence=json.loads(self.guest('a','cat','/root/union-test/crash-evidence.json').stdout)
        assert evidence['operationID']==op['operationID'] and evidence['stopConfirmed']
        self.wait(self.healthy);self.wait(self.application)
        self.shell('a', f"test ! -e {STATE}/staging/{op['operationID']}.ready\ntest ! -e {STATE}/staging/{op['operationID']}.partial\nrm -rf {STATE}/nepods/vault/data/vault-data/interrupt-fixture\n")
        return {'action':action,'stopConfirmed':True,'incompleteCopyRemoved':True,'applicationRecovered':True}

    def schedule_outage(self):
        self.doc['spec']['backup']['every']='1m'
        op=self.apply('a',self.doc,self.generation)['result'];self.generation+=1
        self.wait(lambda:self.done('a',op));self.wait(self.healthy)
        for node in ('b','c'):self.block(node,True)
        try:
            # No backup.run/deliver commands: two slots fill bounded staging.
            def full():
                v=self.status();s=v.get('staging') or {}
                return v if s.get('copies')==2 and s.get('errorCode')=='staging_limit' else None
            value=self.wait(full,360)
            assert value['staging']['bytes']<=1<<30
            before=self.guest('a','ls',STATE+'/staging').stdout
            self.guest('a','systemctl','restart','union-agent')
            self.wait(full)
            assert before==self.guest('a','ls',STATE+'/staging').stdout
            self.application()
        finally:
            for node in ('b','c'):self.block(node,False)
        self.wait(lambda: self.status()['resource']['protectionState']=='protected',360)
        self.doc['spec']['backup']['every']='30m'
        op=self.apply('a',self.doc,self.generation)['result'];self.generation+=1
        self.wait(lambda:self.done('a',op));self.wait(self.healthy)
        return {'withoutControllerMutations':True,'bothReceiversBlocked':True,'stagingCopies':2,'undeliveredRetainedAfterRestart':True,'automaticDeliveryRecovered':True}

    def run_checks(self):
        self.check('clean_install_and_first_backup',self.setup)
        self.check('installer_checksum_and_state_preservation',self.install_check)
        self.check('independent_B_C_application_restore',self.independent_restore)
        self.check('receiver_real_reboot',self.reboot_receiver)
        self.check('network_partition_independent_delivery_retry',self.single_outage)
        self.check('source_insufficient_disk_space',self.source_space)
        self.check('SIGKILL_during_stopped_copy',lambda:self.crash_copy('kill'))
        self.check('host_reboot_during_stopped_copy',lambda:self.crash_copy('reboot'))
        self.check('autonomous_schedule_both_receivers_down_staging_limit',self.schedule_outage)
        self.check('disaster_recovery_and_manual_cutover',self.recovery)
        self.report['releaseGate']='candidate_local_arm64_passed'
        self.report['remainingReleaseChecks']=[f'native {self.report["environment"]["os"]} amd64 VM/VPS acceptance','public DNS/HTTPS and external Bitwarden client','independent provider/power/network failure domains']
        self.save_report()

    def recovery(self):
        saved=self.backup('disaster-source');self.wait(lambda:self.done('a',saved))
        snapshots=self.wait(lambda:self.delivered(saved),600)
        offsite=self.home.with_name(self.home.name+'-offsite');offsite.mkdir(mode=0o700)
        controller=str(ROOT/'bin/union')
        self.run([controller,'recovery','keygen','--public-key',str(offsite/'public.json'),'--private-key',str(offsite/'private.json')])
        self.copy('a',offsite/'public.json','/root/union-test/public.json')
        self.guest('a','union','recovery','export','--socket',SOCKET,'--id','vault','--public-key','/root/union-test/public.json','--out','/root/union-test/kit.json')
        (offsite/'kit.json').write_bytes(self.guest('a','cat','/root/union-test/kit.json').stdout)
        (offsite/'kit.json').chmod(0o600)
        # The public request response is encrypted. The recipient private key never visits A.
        assert b'fixture-encryption' not in (offsite/'kit.json').read_bytes()
        started=time.monotonic()
        checkpoint={'snapshots':snapshots,'fixture':json.loads(self.fixture),'startedMonotonic':started,'offsite':str(offsite)}
        (self.home/'recovery-checkpoint.json').write_text(json.dumps(checkpoint))
        # Trusted manual fencing BEFORE allowing a new serving instance.
        self.shell('a',"""systemctl stop union-agent
systemctl disable union-agent
for id in $(docker ps -aq); do docker update --restart=no "$id" >/dev/null; done
for id in $(docker ps -q); do docker stop "$id" >/dev/null; done
systemctl mask --now docker.service docker.socket
""")
        self.lima('stop','a',timeout=120,check=False)
        assert json.loads(self.lima('list','a','--json').stdout)['status']=='Stopped'
        return self.recovery_finish(checkpoint)

    def recovery_finish(self,checkpoint):
        assert json.loads(self.lima('list','a','--json').stdout)['status']=='Stopped'
        started=checkpoint['startedMonotonic'];snapshots=checkpoint['snapshots'];offsite=Path(checkpoint['offsite'])
        fresh=self.prepare_node('d')
        assert not self.guest('d','docker','images','-q').stdout.strip()
        if checkpoint.get('fixture'):
            self.write('d','/root/union-test/fixture.json',json.dumps(checkpoint['fixture']))
        for name in ('kit.json','private.json'):
            self.copy('d',offsite/name,'/root/union-test/'+name)
        self.shell('d',"iptables -I OUTPUT -p tcp --dport 443 -j REJECT\niptables -I OUTPUT -p tcp --dport 80 -j REJECT\nip6tables -I OUTPUT -p tcp --dport 443 -j REJECT\nip6tables -I OUTPUT -p tcp --dport 80 -j REJECT\niptables -I OUTPUT -o docker0 -j ACCEPT\n")
        pull=self.guest('d','docker','pull',IMAGE,timeout=45,check=False)
        assert pull.returncode!=0 and not self.guest('d','docker','images','-q').stdout.strip()
        recovered={}
        for node in ('b','c'):
            start=time.monotonic()
            out=self.guest('d','union','recovery','restore','--kit','/root/union-test/kit.json','--private-key','/root/union-test/private.json','--destination','backup-'+node,'--snapshot',snapshots['backup-'+node]['snapshotID'],'--work-dir','/root/union-test/recovery-'+node,timeout=600)
            result=json.loads(out.stdout);assert result['verified']
            cid=result['containerID']
            inspected=json.loads(self.guest('d','docker','inspect',cid).stdout)[0]
            assert not inspected['State']['Running'] and inspected['HostConfig']['NetworkMode']=='none' and not inspected['HostConfig']['PortBindings']
            self.guest('d','docker','start',cid)
            self.wait(lambda:self.application('d',cid))
            self.guest('d','docker','stop',cid)
            recovered[node]={'restoreAndApplicationCheckSeconds':round(time.monotonic()-start,3),'imageID':result['imageID'],'loginCipherAttachment':True}
        # Exercise the documented manual activation on D using the validated image
        # and data. It remains outside agent ownership until an explicit adoption exists.
        self.shell('d',"""python3 - <<'PY'
import json,subprocess,shutil,os
from pathlib import Path
root=Path('/root/union-test/recovery-c')
r=json.loads((root/'result.json').read_text())
c=json.loads(subprocess.check_output(['docker','inspect',r['containerID']]))[0]
assert not c['State']['Running']
data=next(m['Source'] for m in c['Mounts'] if m['Destination']=='/data')
Path('/srv/recovered-vault').mkdir(mode=0o700)
shutil.copytree(data,'/srv/recovered-vault/data')
data='/srv/recovered-vault/data'
secret=(root/'secrets/admin-token').read_text().rstrip('\\n')
env=Path('/root/union-test/activation.env');env.write_text('DOMAIN=http://127.0.0.1:18080\\nSIGNUPS_ALLOWED=false\\nADMIN_TOKEN='+secret+'\\n');env.chmod(0o600)
subprocess.run(['docker','run','-d','--pull=never','--name','recovered-vault','--restart=on-failure:3','--mount','type=bind,src='+data+',dst=/data','-p','127.0.0.1:18080:80','--env-file',str(env),r['imageID']],check=True,stdout=subprocess.DEVNULL)
PY
""")
        self.wait(lambda:self.application('d'))
        rto=round(time.monotonic()-started,3)
        # Old A is allowed to return only AFTER its startup paths were fenced.
        self.lima('start','a','--timeout=5m',timeout=360)
        assert self.guest('a','systemctl','is-active','union-agent',check=False).returncode!=0
        assert self.guest('a','systemctl','is-active','docker',check=False).returncode!=0
        assert self.guest('a','systemctl','is-enabled','docker',check=False).stdout.strip()==b'masked'
        self.application('d')
        return {'replacement':fresh,'registryBlocked':True,'oldAUnavailableDuringRestore':True,'oldAReturnedFenced':True,'recovery':recovered,'rtoIncludingCleanHostProvisionAndBothRestoreChecksSeconds':rto,'manualServingInstance':'recovered-vault','publicHTTPS':'not_tested','timingNote':checkpoint.get('timingNote','Measured from source fencing through clean D provisioning and both restore checks.')}


def main():
    p=argparse.ArgumentParser(description=__doc__)
    p.add_argument('action',choices=('prepare','run','recover','stop'))
    p.add_argument('--home',type=Path,required=True)
    p.add_argument('--bundle',type=Path,required=True)
    p.add_argument('--image',type=Path,help='optional verified local minimal Ubuntu image')
    p.add_argument('--ubuntu', choices=UBUNTU_IMAGES, default='24.04', help='Ubuntu release for prepare')
    a=p.parse_args();lab=Lab(a.home,a.bundle,a.image,a.ubuntu)
    if a.action=='prepare':lab.prepare()
    else:
        assert (lab.home/'union-disposable-lab').read_text()=='union-stage12-v1\n'
        if a.action=='stop':
            for n in ('a','b','c','d'):lab.lima('stop',n,check=False,timeout=120)
            return
        lab.report=json.loads((lab.home/'report.json').read_text())
        with lab.bundle.open('rb') as bundle_file:
            if hashlib.file_digest(bundle_file, 'sha256').hexdigest() != lab.report['environment']['bundleSHA256']:
                raise ValueError('bundle differs from the one installed during prepare')
        lab.ubuntu = lab.report['environment']['os'].removeprefix('Ubuntu ')
        if a.action=='recover':
            checkpoint=json.loads((lab.home/'recovery-checkpoint.json').read_text())
            assert lab.report['checks'][-1]['name']=='disaster_recovery_and_manual_cutover'
            assert lab.report['checks'][-1]['status']=='failed'
            assert all(c['status']=='passed' for c in lab.report['checks'][:-1])
            lab.report.setdefault('priorAttempts',[]).append(lab.report['checks'].pop())
            lab.check('disaster_recovery_and_manual_cutover',lambda:lab.recovery_finish(checkpoint))
            lab.report['releaseGate']='candidate_local_arm64_passed_after_harness_fix'
            lab.report['remainingReleaseChecks']=[f'native {lab.report["environment"]["os"]} amd64 VM/VPS acceptance','public DNS/HTTPS and external Bitwarden client','independent provider/power/network failure domains']
            lab.save_report();return
        if lab.report['checks']:raise SystemExit('run requires a fresh lab; prior evidence must not be overwritten')
        lab.run_checks()


if __name__=='__main__':main()
