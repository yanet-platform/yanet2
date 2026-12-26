"""Publish the L3B service bound to the option-vector VIP through the v2 gateway."""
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
CLI = '/tmp/yanet/cli/yanet-cli-l3b'


def cli(*args, document=None):
    with tempfile.NamedTemporaryFile(mode='w') as f:
        if document is not None:
            json.dump(document, f)
            f.flush()
            args += ('--file', f.name)
        command = [
            CLI, 'v2', *args, '--format', 'json',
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
    permit = cli('prepare-create', kind, name)
    command = 'vs' if kind == 'virtual-service' else kind
    cli(command, 'create', '--name', name, '--permit', permit['permit'], document=document)
    return {'name': name, 'incarnation': permit['planned_incarnation']}


def wait_adopted(name):
    expected = EXPECTED.read_text()
    if not expected:
        raise SystemExit('missing module incarnation')
    deadline = time.monotonic() + 15
    last = None
    while time.monotonic() < deadline:
        last = cli('module-config', 'status', '--name', name)
        if last.get('adoption') == 1 and last['object']['incarnation'] == expected:
            return
        time.sleep(0.1)
    raise SystemExit(f'l3b module was not adopted: {last}')


def publish():
    state = cli('service', 'get', '--name', SERVICE)
    if (state['source'], state['key'], state['revision']) != ('lab', 'http', '1') or state['policy_mode'] != 'rules' or not state['policy_token']:
        raise SystemExit('operator policy not confirmed')
    parent = dict(name=SERVICE, incarnation=state['accepted']['incarnation'])
    document = dict(parent=parent,
                    key=dict(vip='192.0.2.1', protocol='tcp', port=443),
                    scheduler='wrr', source_base_ipv4='203.0.113.2',
                    reals=dict(members=[dict(destination='192.0.2.11', initial_weight=1)]))
    virtual_service = create('virtual-service', VIRTUAL_SERVICE, document)
    page = cli('vs', 'list', '--parent', parent['name'], '--parent-incarnation', parent['incarnation'])
    if (not page['complete'] or len(page['members']) != 1
            or page['members'][0]['retiring'] or not page['members'][0]['token']
            or not virtual_service.items() <= page['members'][0].items()):
        raise SystemExit(f"unexpected Service membership: {page}")
    link = dict(service=parent, membership_revision=page['membership_revision'])
    module = create('module-config', MODULE, dict(services=dict(members=[link])))
    EXPECTED.write_text(module['incarnation'])


if __name__ == '__main__':
    if sys.argv[1:] == ['wait']:
        wait_adopted(MODULE)
    else:
        publish()
