"""macOS only. Synthetic Work, pinned local CPA fixture, no live mode or credentials."""
import hashlib
import json
import os
from pathlib import Path
import runpy
import subprocess
import sys
import tempfile

SRC = Path(__file__).resolve().parents[1]
HOST = SRC.parent / 'relay-build/cpa-fixture'


def run(root):
    assert hashlib.sha256(HOST.read_bytes()).hexdigest() == 'e20e808c0949351dcd7143b602ce35a7043fb766ef6445ff8d4a036d498fce44'
    host = runpy.run_path(str(SRC / 'tests/host.py'))
    assert host['HOST'] == '127.0.0.1'
    lib = root / 'test-only.dylib'
    goenv = dict(PATH=os.environ['PATH'], HOME=os.environ['HOME'], TMPDIR=str(root), GOWORK='off',
                 GOENV='off', GOPROXY='off', GOSUMDB='off', GOVCS='*:off', GOTELEMETRY='off',
                 GOTOOLCHAIN='local', CGO_ENABLED='1')
    subprocess.run(['go', 'build', '-buildvcs=false', '-mod=readonly', '-trimpath', '-buildmode=c-shared',
                    '-o', lib, './doubaowork'], cwd=SRC, env=goenv, check=True, timeout=120)
    with host['fixture'](root) as stub:
        lab = host['Lab'](root, HOST, fixture_server=stub)
        assert lab.port != 8317
        (lab.auths / 'doubaowork-fixture.json').write_text(json.dumps(host['sample']()))
        messages = []

        def invoke(mode):
            env = dict(PATH='/usr/bin:/bin', HOME=str(root), ELECTRON_RUN_AS_NODE='1',
                       DSH_INSTALL_DIR=os.environ['DSH_INSTALL_DIR'])
            payload = dict(port=lab.port, token=lab.user, messages=messages, mode=mode)
            proc = subprocess.run([os.environ['DSH_NODE_EXECUTABLE'], SRC / 'tests/dsh_resume.mjs'], cwd=root,
                                  env=env, input=json.dumps(payload), capture_output=True, text=True, timeout=25)
            if proc.returncode:
                print(proc.stderr.replace(lab.user, '[fixture]')[:700], file=sys.stderr)
                raise RuntimeError('local SDK assertion failed')
            return json.loads(proc.stdout)

        for i, text in enumerate(('FIRST', 'NEXT', 'LAST')):
            with lab.restart() if i else lab.start('sdk', host['NEW'], lib):
                messages.append(dict(role='user', content=[dict(type='text', text=text)], timestamp=i+1))
                if i == 0:
                    assert invoke('default')['status'] == invoke('agent')['status'] == 400
                    assert not stub.histories
                messages.append(invoke('opt-in')['answer'])
                assert stub.native == len(stub.histories) == i+1
                assert stub.efforts == [(3, '3')] * (i+1)  # SDK low -> Work catalog level 3
                assert not (stub.unknown or stub.ark_posts or stub.checkins)
        print('PASS: SDK opt-in 3/3, CPA restarts 2, creations 1, continuations 2, default/agent 400, real requests 0')


if __name__ == '__main__':
    if sys.platform != 'darwin' or not __debug__ or not sys.flags.isolated or len(sys.argv) != 1:
        sys.exit('Use python3 -I tests/dsh_resume.py in the macOS fixture workspace')
    os.umask(0o077)
    with tempfile.TemporaryDirectory(prefix='dw-resume-sdk-') as tmp:
        root = Path(tmp).resolve()
        assert root.parent == Path(tempfile.gettempdir()).resolve() and root.name.startswith('dw-resume-sdk-')
        run(root)
