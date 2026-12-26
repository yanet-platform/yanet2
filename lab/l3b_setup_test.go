package lab_test

import (
	"os/exec"
	"testing"
)

// TestL3bLabSetupScriptsPublishBoundObjects drives the L3B and unrdup scene
// setup scripts against a mocked v2 CLI: the scripts must request creates
// through v2 permits, wait only for adoption, and write the unrdup YAML with
// the nonzero 64-hex identities the current unrdup CLI requires.
func TestL3bLabSetupScriptsPublishBoundObjects(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	command := exec.Command(python, "-B", "-c", `
import base64, collections, importlib.util, json, pathlib, subprocess, tempfile
from unittest.mock import patch

def load(path, name):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module

def ident(tag):
    return base64.b64encode((tag.encode() + b'\x00' * 32)[:32]).decode()

def adopted_status(adoption=1):
    return json.dumps({'object': {'name': 'l3b-lab', 'incarnation': ident('mod')}, 'adoption': adoption, 'end': {'complete': True}}).encode()

def fake_l3b(argv, adoption=1, **kwargs):
    assert argv[argv.index('--endpoint')+1] == 'grpcs://127.0.0.1:9443'
    assert argv[argv.index('--ca')+1] == '/run/l3b/ca.pem'
    assert argv[argv.index('--client-cert')+1] == '/run/l3b/l3b-operator.pem'
    assert argv[argv.index('--client-key')+1] == '/run/l3b/l3b-operator.key'
    action = argv[2]
    if action == 'prepare-create':
        tag = {'virtual-service': 'vs', 'module-config': 'mod'}[argv[3]]
        return json.dumps({'permit': tag + '==', 'valid_for_ms': 1000, 'planned_incarnation': ident(tag)}).encode()
    if action == 'service':
        assert argv[3] == 'get'
        return json.dumps(dict(accepted=dict(incarnation=ident('svc')), source='lab', key='http', revision='1', policy_mode='rules', policy_token=ident('acl'))).encode()
    if action == 'vs' and argv[3] == 'list':
        assert argv[argv.index('--parent-incarnation')+1] == ident('svc')
        return json.dumps(dict(complete=True, members=[dict(name='l3b-lab-vs', incarnation=ident('vs'), token=ident('token'), retiring=False)], membership_revision=ident('revision'))).encode()
    if action == 'vs' and argv[3] == 'create':
        document = json.loads(pathlib.Path(argv[argv.index('--file')+1]).read_text())
        assert document['reals'] == dict(members=[dict(destination='192.0.2.11', initial_weight=1)])
    if action == 'module-config' and argv[3] == 'create':
        document = json.loads(pathlib.Path(argv[argv.index('--file')+1]).read_text())
        assert document == dict(services=dict(members=[dict(service=dict(name='l3b-lab-svc', incarnation=ident('svc')), membership_revision=ident('revision'))]))
    if action in ('vs', 'module-config'):
        if 'status' in argv:
            return adopted_status(adoption)
        return json.dumps({'message': 'accepted'}).encode()
    raise AssertionError(argv)

def check_permanent(wait):
    with patch('subprocess.check_output', side_effect=[subprocess.CalledProcessError(1, 'cli', b'invalid')]):
        try:
            wait('lab')
        except SystemExit as error:
            assert str(error) == 'invalid'
        else:
            raise AssertionError('ignored permanent CLI error')

def check_wait(setup, wait, adoption=1):
    assert setup.EXPECTED.read_text() == ident('mod')
    stale = json.dumps({'object': {'incarnation': ident('old')}, 'adoption': adoption}).encode()
    replies = [subprocess.CalledProcessError(4, 'cli', b'unavailable'), stale, adopted_status(4 if adoption == 1 else 1), adopted_status(adoption)]
    with patch('subprocess.check_output', side_effect=replies) as calls, patch('time.sleep'), patch('time.monotonic', side_effect=[0,1,2,3,4]):
        wait('l3b-lab')
        assert calls.call_count == 4
    check_permanent(wait)

with patch.dict('sys.modules', demo=load('scenarios/l3b-five-reals/demo.py', 'demo')):
    monitor = load('scenarios/l3b-ha/monitor.py', 'monitor')
vip = monitor.vips[0]
with patch.object(monitor.http.client, 'HTTPConnection') as conn:
    response = conn.return_value.getresponse.return_value
    response.status = 200
    response.read.side_effect = [b'\xff', b'real-1 (127.0.0.1:18081)']
    conn.return_value.getresponse.side_effect = [
        monitor.http.client.BadStatusLine('real-1\r\n'), OSError(monitor.errno.ENETUNREACH, 'offline'),
        ConnectionRefusedError(), TimeoutError(), response, response]
    assert not monitor.request(vip).startswith('real-')
    assert monitor.request(vip) == 'Network is unreachable'
    assert monitor.request(vip) == 'Connection refused'
    assert monitor.request(vip) == 'timed out'
    assert not monitor.request(vip).startswith('real-')
    assert monitor.request(vip) == 'real-1'

observed = []
def observe_poll(_):
    observed.append(monitor.states[vip])
    if len(observed) == 3:
        raise StopIteration

with patch.object(monitor.demo, 'VIPS', {'demo': (vip,)}), \
     patch.object(monitor.demo, 'status', side_effect=[monitor.http.client.IncompleteRead(b''), subprocess.CalledProcessError(1, 'guest'), {'reals': []}]), \
     patch('time.sleep', side_effect=observe_poll), patch('builtins.print'):
    monitor.states[vip] = {'stale': True}
    try:
        monitor.gateway()
    except StopIteration:
        pass
    assert observed == [None, None, dict(health_eligible=[], admin_enabled=[], selector_weight=[])]

counts = collections.Counter()
def samples():
    for up, successes in [(False, 10), (False, 11), (True, 11), (True, 12)]:
        counts['real-1'] = successes
        yield [(vip, up, up)]
with patch.object(monitor, 'vips', [vip]), patch.object(monitor, 'routes', side_effect=samples()), \
     patch('threading.Thread'), patch('collections.Counter', return_value=counts), \
     patch('time.sleep'), patch('time.monotonic', side_effect=[0, 0, 1, 2, 3, 3]), patch('builtins.print') as output:
    try:
        monitor.dashboard()
    except StopIteration:
        pass
    assert [call.args[0] for call in output.call_args_list if 'recovery' in call.args[0]] == [f'{vip} HTTP recovery observed after 3.00s']

with tempfile.TemporaryDirectory() as directory:
    options = load('scenarios/l3b-options/setup.py', 'l3b_options_setup')
    options.EXPECTED = pathlib.Path(directory, 'options')
    with patch.object(options.subprocess, 'check_output', side_effect=fake_l3b) as calls:
        options.publish()
        assert calls.call_count == 6
    def incomplete(argv, **kwargs):
        assert argv[2:4] != ['prepare-create', 'module-config']
        reply = fake_l3b(argv, **kwargs)
        if argv[2:4] == ['vs', 'list']:
            return json.dumps(dict(json.loads(reply), complete=False)).encode()
        return reply
    with patch.object(options.subprocess, 'check_output', side_effect=incomplete):
        try:
            options.publish()
        except SystemExit as error:
            assert 'membership' in str(error)
        else:
            raise AssertionError('confirmed a partial membership page')
    check_wait(options, options.wait_adopted)
    for scenario in ('unrdup-a7', 'unrdup-a7-samepath'):
        setup = load(f'scenarios/{scenario}/setup.py', scenario.replace('-', '_'))
        setup.EXPECTED = pathlib.Path(directory, scenario)
        setup.UNRDUP_CONFIG = directory + '/unrdup.yaml'
        adoption = 4 if scenario == 'unrdup-a7' else 1
        def fake(argv, **kwargs):
            if argv[0] == setup.L3B_CLI:
                return fake_l3b(argv, adoption=adoption, **kwargs)
            if argv[0] == setup.UNRDUP_CLI:
                if argv[1] == 'update':
                    return b'revision: abc\n'
                if argv[1] == 'show':
                    assert '--format' in argv and 'json' in argv
                    return json.dumps({'name': 'unrdup-lab', 'revision': 'aa' * 32,
                                       'observed': {'generation': 1, 'adopted': True,
                                                    'budgets': [{'vip': '192.0.2.1',
                                                                 'available': True, 'fanout_ready': True}],
                                                    'counters': []}}).encode()
            raise AssertionError(argv)
        with patch.object(setup.subprocess, 'check_output', side_effect=fake):
            setup.publish()
            setup.wait_l3b_adopted('l3b-lab')
            setup.wait_unrdup_adopted('unrdup-lab')
        check_wait(setup, setup.wait_l3b_adopted, adoption)
        check_permanent(setup.wait_unrdup_adopted)
        text = pathlib.Path(setup.UNRDUP_CONFIG).read_text()
        assert base64.b64decode(ident('svc')).hex() not in text
        for tag in ('vs', 'mod'):
            assert base64.b64decode(ident(tag)).hex() in text
        assert 'ingress: "01:00.0"' in text and 'fanout_burst: 1' in text
`)
	command.Dir = "."
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("lab setup scripts: %v\n%s", err, output)
	}
}
