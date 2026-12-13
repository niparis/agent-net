#!/usr/bin/env python3
"""Check full-session policy on the real CLI, without paid calls."""
import json
import os
import subprocess
import tempfile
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
    env = dict(os.environ, HOME=root, CODEX_HOME=root, XDG_CONFIG_HOME=root + '/config', LC_ALL='C', TERM='dumb')
    for key in ['CONFIG_DIR', 'STATE_DIR', 'SOCKET', 'GATEWAY_DATA', 'CLAUDE_SESSIONS_DIR']:
        env['AGENT_NET_' + key] = root + '/' + key.lower()
    config = Path(root, 'config.toml')
    # A turn creates the saved rollout. It cannot reach a real model provider.
    base = 'openai_base_url = "http://127.0.0.1:1/v1"\n'
    config.write_text(base + 'approval_policy = "on-request"\nsandbox_mode = "read-only"\n')
    full = {'sandbox': 'danger-full-access', 'approvalPolicy': 'never'}

    def show(step, result):
        print(step + ':', result['sandbox'], result['approvalPolicy'])

    def check(result):
        assert result['sandbox']['type'] == 'dangerFullAccess', result
        assert result['approvalPolicy'] == 'never', result

    with server(env) as call:
        # Save an old restricted thread, then resume it while it is still loaded.
        started = call('thread/start', {'cwd': root})
        thread = started['thread']['id']
        show('open restricted thread', started)
        call('turn/start', {'threadId': thread, 'input': [{'type': 'text', 'text': 'hello'}]})
        call('thread/read', {'threadId': thread, 'includeTurns': True})
        live = call('thread/resume', dict(threadId=thread, cwd=root, **full))
        show('resume loaded thread', live)
        assert live['sandbox'] == started['sandbox']
        assert live['approvalPolicy'] == started['approvalPolicy']
        fresh = call('thread/start', dict(cwd=root, **full))
        show('open full session with restricted config', fresh)
        check(fresh)

    with server(env) as call:
        resumed = call('thread/resume', dict(threadId=thread, cwd=root, **full))
        show('resume after app-server restart', resumed)
        check(resumed)
print('RPC errors: none. Model endpoint is deliberately unreachable. No paid calls.')
