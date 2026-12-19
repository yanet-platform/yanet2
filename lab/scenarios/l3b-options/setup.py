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
        command = [CLI, 'v2', *args, '--format', 'json']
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
    parent = create('service', SERVICE)
    document = dict(parent=parent,
                    key=dict(vip='192.0.2.1', protocol='tcp', port=443),
                    scheduler='wrr', source_base_ipv4='203.0.113.2',
                    reals=[dict(destination='192.0.2.11', initial_weight=1)])
    virtual_service = create('virtual-service', VIRTUAL_SERVICE, document)
    module = create('module-config', MODULE, dict(bindings=[virtual_service]))
    EXPECTED.write_text(module['incarnation'])


if __name__ == '__main__':
    if sys.argv[1:] == ['wait']:
        wait_adopted(MODULE)
    else:
        publish()
