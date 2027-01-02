"""Publish matching L3B objects and a bound unrdup config for the unrdup-a7 carrier."""
import base64
import json
import pathlib
import subprocess
import sys
import tempfile
import time

SERVICE = 'l3b-lab-svc'
VIRTUAL_SERVICE = 'l3b-lab-vs'
MODULE = 'l3b-lab'
EXPECTED = pathlib.Path(__file__).with_suffix('.incarnation')
UNRDUP = 'unrdup-lab'
L3B_CLI = '/tmp/yanet/cli/yanet-cli-l3b'
UNRDUP_CLI = '/tmp/yanet/cli/yanet-cli-unrdup'
UNRDUP_CONFIG = '/tmp/yanet/config/unrdup-lab.yaml'


def l3b_cli(*args, document=None):
    with tempfile.NamedTemporaryFile(mode='w') as f:
        if document is not None:
            json.dump(document, f)
            f.flush()
            args += ('--file', f.name)
        command = [
            L3B_CLI, 'v2', *args, '--format', 'json',
            '--endpoint', 'grpcs://127.0.0.1:9443', '--ca', '/run/l3b/ca.pem',
            '--client-cert', '/run/l3b/l3b-operator.pem', '--client-key', '/run/l3b/l3b-operator.key',
        ]
        try:
            output = subprocess.check_output(command)
        except subprocess.CalledProcessError as error:
            if args[:2] == ('module-config', 'status') and error.returncode == 4:
                return {'error': error.output.decode()}
            raise SystemExit(error.output.decode()) from error
        return json.loads(output)


def create(kind, name, document=None):
    permit = l3b_cli('prepare-create', kind, name)
    command = 'vs' if kind == 'virtual-service' else kind
    l3b_cli(command, 'create', '--name', name, '--permit', permit['permit'], document=document)
    return {'name': name, 'incarnation': permit['planned_incarnation']}


def identity(base64_identity):
    return base64.b64decode(base64_identity).hex()


def wait_l3b_adopted(name):
    expected = EXPECTED.read_text()
    if not expected:
        raise SystemExit('missing module incarnation')
    deadline = time.monotonic() + 15
    last = None
    while time.monotonic() < deadline:
        last = l3b_cli('module-config', 'status', '--name', name)
        # NOT_APPLICABLE means all workers adopted the generation without an L3B position.
        if last.get('adoption') == 4 and last['object']['incarnation'] == expected:
            return
        time.sleep(0.1)
    raise SystemExit(f'l3b module was not adopted: {last}')


def wait_unrdup_adopted(name):
    deadline = time.monotonic() + 15
    last = ''
    while time.monotonic() < deadline:
        try:
            output = subprocess.check_output([UNRDUP_CLI, 'show', '--name', name, '--format', 'json'])
            last = output.decode()
            view = json.loads(last)
            observed = view.get('observed') or {}
            budgets = observed.get('budgets') or []
            if observed.get('adopted') and budgets and budgets[0].get('fanout_ready'):
                return
        except subprocess.CalledProcessError as error:
            last = error.output.decode()
            if error.returncode != 4:
                raise SystemExit(last) from error
        time.sleep(0.1)
    raise SystemExit('unrdup config was not adopted: ' + last)


def publish():
    state = l3b_cli('service', 'get', '--name', SERVICE)
    if (state['source'], state['key'], state['revision']) != ('lab', 'http', '1') or not state['policy_token']:
        raise SystemExit('operator policy not confirmed')
    parent = dict(name=SERVICE, incarnation=state['accepted']['incarnation'])
    document = dict(parent=parent,
                    key=dict(vip='192.0.2.1', protocol='tcp', port=443),
                    scheduler='wrr', source_base_ipv4='203.0.113.2',
                    reals=dict(members=[dict(destination='192.0.2.11', initial_weight=1)]))
    virtual_service = create('virtual-service', VIRTUAL_SERVICE, document)
    page = l3b_cli('vs', 'list', '--parent', parent['name'], '--parent-incarnation', parent['incarnation'])
    if (not page['complete'] or len(page['members']) != 1
            or page['members'][0]['retiring'] or not page['members'][0]['token']
            or not virtual_service.items() <= page['members'][0].items()):
        raise SystemExit(f"unexpected Service membership: {page}")
    link = dict(service=parent, membership_revision=page['membership_revision'])
    module = create('module-config', MODULE, dict(services=dict(members=[link])))
    EXPECTED.write_text(module['incarnation'])
    pathlib.Path('/tmp/yanet/config').mkdir(parents=True, exist_ok=True)
    pathlib.Path(UNRDUP_CONFIG).write_text(f'''source_v4: "203.0.113.2/32"
services:
  - vip: "192.0.2.1"
    module_incarnation: "{identity(module['incarnation'])}"
    ingress: "01:00.0"
    peers: ["198.51.100.20"]
    locals: ["203.0.113.2"]
    fanout_rate: 1
    fanout_burst: 1
    endpoints:
      - port: 443
        proto: tcp
        vs_incarnation: "{identity(virtual_service['incarnation'])}"
''')
    try:
        subprocess.check_output([UNRDUP_CLI, 'update', '--name', UNRDUP, UNRDUP_CONFIG])
    except subprocess.CalledProcessError as error:
        raise SystemExit(error.output.decode()) from error


if __name__ == '__main__':
    if sys.argv[1:] == ['wait']:
        wait_l3b_adopted(MODULE)
        wait_unrdup_adopted(UNRDUP)
    else:
        publish()
