"""An intact facade cannot conceal a missing runtime package in a payload."""
import importlib.util
import importlib
import json
from pathlib import Path
import sys
import zipfile

import pytest

REPO = Path(__file__).resolve().parents[1]
SCRIPTS = REPO / 'skills/token-optimizer/scripts'


def _tree_version():
    """The release this checkout pins; literals here rot on every version bump."""
    return json.loads((REPO / '.claude-plugin' / 'plugin.json').read_text(encoding='utf-8'))['version']
sys.path.insert(0, str(SCRIPTS))


@pytest.mark.parametrize('missing', [
    'skills/token-optimizer/scripts/_measure/pricing.py',
    'skills/token-optimizer/scripts/_measure/transcript_stream.py',
    'skills/token-optimizer/scripts/_measure/checkpoint_direction.py',
    'skills/token-optimizer/scripts/_measure/checkpoint_retention.py',
    'skills/token-optimizer/scripts/session_store_guard.py',
])
def test_cloud_payload_refuses_missing_domain(tmp_path, missing):
    import cloud_kit
    from _measure import RUNTIME_SOURCES
    for relative in cloud_kit._REQUIRED:
        path = tmp_path / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.touch()
    cloud_kit._validate_tree(tmp_path)
    package = tmp_path / 'skills/token-optimizer/scripts/_measure'
    assert all((package / name).is_file() for name in RUNTIME_SOURCES)
    (tmp_path / missing).unlink()
    with pytest.raises(cloud_kit.KitError, match=Path(missing).name):
        cloud_kit._validate_tree(tmp_path)


def test_runtime_manifest_and_hook_warmer_match():
    import cloud_kit
    from _measure import RUNTIME_SOURCES
    actual = {path.name for path in (SCRIPTS / '_measure').glob('*.py')}
    assert set(RUNTIME_SOURCES) == actual, (
        f'RUNTIME_SOURCES drift vs _measure/: missing={sorted(actual - set(RUNTIME_SOURCES))}, '
        f'extra={sorted(set(RUNTIME_SOURCES) - actual)}'
    )
    assert len(RUNTIME_SOURCES) == len(set(RUNTIME_SOURCES))
    assert {'transcript_stream.py', 'checkpoint_direction.py', 'checkpoint_retention.py', 'pt_resume_cues.py'} <= set(RUNTIME_SOURCES)
    spec = importlib.util.spec_from_file_location('split_gate_manifest', REPO / 'hooks/module_runner.py')
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    assert tuple(module._MEASURE_PACKAGE_SOURCES) == RUNTIME_SOURCES
    cloud_measure = {
        rel.removeprefix('skills/token-optimizer/scripts/_measure/')
        for rel in cloud_kit._REQUIRED
        if rel.startswith('skills/token-optimizer/scripts/_measure/')
    }
    assert cloud_measure == actual
    for name in RUNTIME_SOURCES:
        if name != '__init__.py':
            importlib.import_module('_measure.' + Path(name).stem)


def test_cowork_distributable_zip_contains_every_provider(tmp_path):
    import cowork_install
    from _measure import RUNTIME_SOURCES
    payload = cowork_install.build_plugin_payload(REPO, tmp_path)
    archive = cowork_install._zip(payload)
    with zipfile.ZipFile(archive) as stream:
        for name in RUNTIME_SOURCES:
            relative = 'skills/token-optimizer/scripts/_measure/' + name
            matches = [member for member in stream.namelist() if member.endswith('/' + relative) or member == relative]
            assert len(matches) == 1
            assert stream.read(matches[0]) == (SCRIPTS / '_measure' / name).read_bytes()


def _smoke(payload, work):
    """Version, JSON management and pricing through the direct CLI and the hook launcher."""
    import os
    import subprocess
    home = work / 'home é with spaces'
    home.mkdir(parents=True, exist_ok=True)
    cwd = work / 'outside source'
    cwd.mkdir(parents=True, exist_ok=True)
    env = {key: value for key, value in os.environ.items()
           if key != 'PYTHONDONTWRITEBYTECODE' and not key.startswith(('CLAUDE', 'TOKEN_OPTIMIZER'))}
    env.update({'HOME': str(home), 'USERPROFILE': str(home), 'CLAUDE_CONFIG_DIR': str(home),
                'XDG_CACHE_HOME': str(home / '.cache'),
                # Compile the 3 MB facade once, outside the payload, not once per call.
                'PYTHONPYCACHEPREFIX': str(work / 'pycache'),
                'TOKEN_OPTIMIZER_REMOTE_LEAN': '1', 'TOKEN_OPTIMIZER_NO_PROC_SCAN': '1',
                'TOKEN_OPTIMIZER_COLD_COMPILE_WAIT_S': '-1', 'PYTHONUTF8': '1'})
    measure = payload / 'skills/token-optimizer/scripts/measure.py'
    commands = ([sys.executable, str(measure), '--version'],
                [sys.executable, str(payload / 'hooks/run.py'), 'skills/token-optimizer/scripts/measure.py', '--version'])
    outputs = []
    for argv in commands:
        proc = subprocess.run(argv, cwd=cwd, env=env, capture_output=True, timeout=30)
        assert not proc.returncode and proc.stdout.strip() and not proc.stderr, (argv, proc)
        outputs.append(proc.stdout)
    assert outputs[0] == outputs[1], 'direct CLI and real hook launcher version bytes differ'
    for name in ('direct', 'hook'):
        normal_home = work / name / 'home é'
        normal_home.mkdir(parents=True)
        settings = normal_home / 'settings.json'
        settings.write_text(json.dumps({'unrelated': True, 'mcpServers': {'fixture': {'command': 'fixture-mcp'}}}),
                            encoding='utf-8')
        normal_env = {**env, 'HOME': str(normal_home), 'USERPROFILE': str(normal_home),
                      'CLAUDE_CONFIG_DIR': str(normal_home), 'TOKEN_OPTIMIZER_RUNTIME': 'claude',
                      'XDG_CACHE_HOME': str(normal_home / '.cache'),
                      'TOKEN_OPTIMIZER_SNAPSHOT_DIR': str(normal_home / 'data')}
        argv = [sys.executable, str(measure)] if name == 'direct' else [
            sys.executable, str(payload / 'hooks/run.py'), 'skills/token-optimizer/scripts/measure.py']
        proc = subprocess.run([*argv, 'api-manage', 'mcp/disable', 'fixture'], cwd=cwd,
                              env=normal_env, input=b'{}', capture_output=True, timeout=30)
        assert not proc.returncode and not proc.stderr and json.loads(proc.stdout).get('ok') is True, (name, proc)
        saved = json.loads(settings.read_text(encoding='utf-8'))
        assert saved.get('unrelated') and 'fixture' in saved.get('_disabledMcpServers', {}), saved
        code = ('import sys, json; sys.path.insert(0, sys.argv[1]); import measure as m; '
                's=m._get_savings_summary(); print(json.dumps({'
                '"cost":m._get_model_cost("claude-sonnet-4-20250514",1000000,1000000,tier="anthropic"),'
                '"integer":m._safe_int("7"),"tokens":s["total_tokens"],"saved":s["total_cost_usd"]}))')
        proc = subprocess.run([sys.executable, '-c', code, str(measure.parent)], cwd=cwd,
                              env=normal_env, capture_output=True, timeout=30)
        assert not proc.returncode and not proc.stderr, (name, proc)
        assert json.loads(proc.stdout) == {'cost': 18, 'integer': 7, 'tokens': 0, 'saved': 0}, (name, proc)
    return outputs[0].decode().strip()


def test_installed_smoke_exercises_normal_json_and_accounting(tmp_path):
    assert _tree_version() in _smoke(REPO, tmp_path)
    # Windows 3.14 CI timed out recompiling the facade on every call; it compiles once, outside the payload.
    assert list((tmp_path / 'pycache').rglob('measure.*.pyc'))
    for name in ('direct', 'hook'):
        settings = json.loads((tmp_path / name / 'home é/settings.json').read_text(encoding='utf-8'))
        assert settings['unrelated'] is True
        assert 'fixture' in settings['_disabledMcpServers']
