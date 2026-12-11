#!/usr/bin/env python3
"""Synthetic Vaultwarden acceptance data, ONLY inside the disposable VM lab."""
import argparse
import json
from pathlib import Path
import subprocess
import urllib.request
import urllib.parse

PAYLOAD = b'stage12-encrypted-attachment\x00\xff'
ROOT = Path('/root/union-test')


def main():
    if not Path('/etc/union-disposable-vm').is_file():
        raise SystemExit('disposable VM required')
    p = argparse.ArgumentParser()
    p.add_argument('action', choices=('seed', 'check'))
    p.add_argument('--container')
    args = p.parse_args()
    def request(path, data=None, token=None, form=None, raw=False):
        headers = {'Device-Type': '8', 'Accept': 'application/json'}
        if token:
            headers['Authorization'] = 'Bearer ' + token
        if data is not None:
            headers['Content-Type'] = 'application/json'
            data = json.dumps(data).encode()
        if form is not None:
            headers['Content-Type'] = 'application/x-www-form-urlencoded'
            data = urllib.parse.urlencode(form).encode()
        if args.container:
            cmd = ['docker', 'exec', '-i', args.container, 'curl', '--noproxy', '*', '--fail', '--silent', '--max-time', '10']
            for k, v in headers.items():
                cmd += ['-H', k + ': ' + v]
            if data is not None:
                cmd += ['--data-binary', '@-']
            result = subprocess.check_output(cmd + ['http://127.0.0.1:80' + path], input=data, stderr=subprocess.DEVNULL)
        else:
            with urllib.request.urlopen(urllib.request.Request('http://127.0.0.1:18080' + path, data=data, headers=headers), timeout=15) as r:
                result = r.read()
        return result if raw else (json.loads(result) if result else None)
    if args.action == 'seed':
        register = request('/identity/accounts/register/send-verification-email', {'email': 'fixture@example.test', 'name': 'Release fixture'})
        request('/identity/accounts/register/finish', {'email': 'fixture@example.test', 'emailVerificationToken': register, 'masterPasswordHash': 'fixture-password-hash', 'key': 'fixture-encrypted-key', 'kdf': 0, 'kdfIterations': 600000})
    token = request('/identity/connect/token', form={'grant_type': 'password', 'username': 'fixture@example.test', 'password': 'fixture-password-hash', 'scope': 'api offline_access', 'client_id': 'cli', 'deviceType': '8', 'deviceIdentifier': 'stage12', 'deviceName': 'Release fixture'})['access_token']
    if args.action == 'seed':
        profile = request('/api/accounts/profile', token=token)
        cipher = request('/api/ciphers', {'encryptedFor': profile['id'], 'type': 1, 'name': 'fixture-encrypted-name', 'login': {'username': 'fixture-encrypted-user', 'password': 'fixture-encrypted-password'}, 'favorite': False, 'reprompt': 0}, token)
        upload = request('/api/ciphers/' + cipher['id'] + '/attachment/v2', {'key': 'fixture-encrypted-key', 'fileName': 'fixture-encrypted-filename', 'fileSize': len(PAYLOAD)}, token)
        boundary = 'union-stage12'
        body = (f'--{boundary}\r\nContent-Disposition: form-data; name="data"; filename="fixture.bin"\r\nContent-Type: application/octet-stream\r\n\r\n'.encode() + PAYLOAD + f'\r\n--{boundary}--\r\n'.encode())
        req = urllib.request.Request('http://127.0.0.1:18080/api' + upload['url'], data=body, headers={'Authorization': 'Bearer ' + token, 'Device-Type': '8', 'Content-Type': 'multipart/form-data; boundary=' + boundary})
        with urllib.request.urlopen(req, timeout=15) as r:
            assert r.status == 200
        metadata = {'cipher': cipher['id'], 'attachment': upload['attachmentId']}
        (ROOT / 'fixture.json').write_text(json.dumps(metadata))
    if (ROOT / 'fixture.json').exists():
        metadata = json.loads((ROOT / 'fixture.json').read_text())
    else:
        # An offsite drill can discover IDs after login; the expected encrypted
        # values and attachment bytes below remain fixed, independent oracles.
        matches=[c for c in request('/api/sync',token=token)['ciphers'] if c['name']=='fixture-encrypted-name']
        assert len(matches)==1 and len(matches[0]['attachments'])==1
        metadata={'cipher':matches[0]['id'],'attachment':matches[0]['attachments'][0]['id']}

    cipher = request('/api/ciphers/' + metadata['cipher'], token=token)
    assert cipher['name'] == 'fixture-encrypted-name' and cipher['login']['password'] == 'fixture-encrypted-password'
    info = request('/api/ciphers/' + metadata['cipher'] + '/attachment/' + metadata['attachment'], token=token)
    url = urllib.parse.urlsplit(info['url'])
    assert request(url.path + '?' + url.query, raw=True) == PAYLOAD
    print(json.dumps({'login': True, 'cipher': True, 'attachment': True}))


if __name__ == '__main__':
    main()
