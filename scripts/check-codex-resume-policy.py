#!/usr/bin/env python3
"""Reproduce persisted policy inheritance on the real CLI, without paid calls."""
import json
import os
import subprocess
import tempfile
import time
from contextlib import contextmanager
from pathlib import Path


@contextmanager
def server(env):
    process = subprocess.Popen(
        ['codex', 'app-server', '--stdio'], env=env, text=True,
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
    )

    def call(method, params):
        process.stdin.write(json.dumps(dict(id=1, method=method, params=params)) + '\n')
        process.stdin.flush()
        for line in process.stdout:
            value = json.loads(line)
            if value.get('id') == 1:
                if 'error' in value:
                    raise RuntimeError(value['error'])
                return value['result']
        raise RuntimeError('app server closed before replying')

    try:
        call('initialize', {'clientInfo': {'name': 'resume-proof', 'version': '1'}})
        yield call
    finally:
        process.terminate()
        process.wait()


print('build:', subprocess.check_output(['git', 'rev-parse', 'HEAD'], text=True).strip())
with tempfile.TemporaryDirectory(prefix='agent-net-resume-') as root:
    env = dict(os.environ, HOME=root, CODEX_HOME=root, XDG_CONFIG_HOME=root + '/config')
    for key in ['CONFIG_DIR', 'STATE_DIR', 'SOCKET', 'GATEWAY_DATA', 'CLAUDE_SESSIONS_DIR']:
        env['AGENT_NET_' + key] = root + '/' + key.lower()
    config = Path(root, 'config.toml')
    # A turn creates the saved rollout. It cannot reach a real model provider.
    base = 'openai_base_url = "http://127.0.0.1:1/v1"\n'
    config.write_text(base)
    with server(env) as call:
        started = call('thread/start', {'cwd': root})
        thread = started['thread']['id']
        print('start:', started['sandbox'], started['approvalPolicy'])
        call('turn/start', {'threadId': thread, 'input': [{'type': 'text', 'text': 'hello'}]})
        call('thread/read', {'threadId': thread, 'includeTurns': True})

    config.write_text(base + 'approval_policy = "never"\nsandbox_mode = "danger-full-access"\n')
    with server(env) as call:
        before = time.monotonic()
        current = call('config/read', {'includeLayers': False, 'cwd': root})['config']
        print('config/read milliseconds:', round((time.monotonic() - before) * 1000, 2))
        print('current:', current['sandbox_mode'], current['approval_policy'])
    for extra in [{}, {'sandbox': current['sandbox_mode'], 'approvalPolicy': current['approval_policy']}]:
        with server(env) as call:
            resumed = call('thread/resume', dict(threadId=thread, **extra))
            print('resume:', extra, resumed['sandbox'], resumed['approvalPolicy'])
            if extra:
                assert resumed['sandbox']['type'] == 'dangerFullAccess'
                assert resumed['approvalPolicy'] == 'never'
            else:
                assert resumed['sandbox'] == started['sandbox']
                assert resumed['approvalPolicy'] == started['approvalPolicy']
print('RPC errors: none. Model endpoint is deliberately unreachable.')
