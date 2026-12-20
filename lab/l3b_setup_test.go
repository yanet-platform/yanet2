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

def fake_l3b(argv, **kwargs):
    action = argv[1]
    if action == 'prepare-create':
        tag = {'service': 'svc', 'virtual-service': 'vs', 'module-config': 'mod'}[argv[2]]
        return json.dumps({'permit': tag + '==', 'valid_for_ms': 1000, 'planned_incarnation': ident(tag)}).encode()
    if action in ('service', 'vs', 'module-config'):
        if 'status' in argv:
            return json.dumps({'object': {'name': 'l3b-lab', 'incarnation': ident('mod')}, 'adoption': 1, 'end': {'complete': True}}).encode()
        return json.dumps({'message': 'accepted'}).encode()
    raise AssertionError(argv)

def check_permanent(wait):
    with patch('subprocess.check_output', side_effect=[subprocess.CalledProcessError(1, 'cli', b'invalid', stderr=b'invalid')]):
        try:
            wait('lab')
        except SystemExit as error:
            assert str(error) == 'invalid'
        else:
            raise AssertionError('ignored permanent CLI error')

def check_wait(setup, wait):
    assert setup.EXPECTED.read_text() == ident('mod')
    stale = json.dumps({'object': {'incarnation': ident('old')}, 'adoption': 1}).encode()
    replies = [subprocess.CalledProcessError(4, 'cli', b'', stderr=b'{"error":{"code":"Unavailable"}}'), stale, fake_l3b(['cli','module-config','status'])]
    with patch('subprocess.check_output', side_effect=replies) as calls, patch('time.sleep'), patch('time.monotonic', side_effect=[0,1,2,3]):
        wait('l3b-lab')
        assert calls.call_count == 3
        assert calls.call_args.kwargs['stderr'] == subprocess.PIPE
    with patch('subprocess.check_output', side_effect=replies[0]), patch('time.sleep'), patch('time.monotonic', side_effect=[0,1,16]):
        try:
            wait('l3b-lab')
        except SystemExit as error:
            assert 'Unavailable' in str(error)
        else:
            raise AssertionError('ignored adoption timeout')
    check_permanent(wait)

with patch.dict('sys.modules', demo=load('scenarios/l3b-five-reals/demo.py', 'demo')):
    monitor = load('scenarios/l3b-ha/monitor.py', 'monitor')
vip = monitor.vips[0]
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
    check_wait(options, options.wait_adopted)
    for scenario in ('unrdup-a7', 'unrdup-a7-samepath'):
        setup = load(f'scenarios/{scenario}/setup.py', scenario.replace('-', '_'))
        setup.EXPECTED = pathlib.Path(directory, scenario)
        setup.UNRDUP_CONFIG = directory + '/unrdup.yaml'
        def fake(argv, **kwargs):
            if argv[0] == setup.L3B_CLI:
                return fake_l3b(argv, **kwargs)
            if argv[0] == setup.UNRDUP_CLI:
                if argv[1] == 'update':
                    return b'revision: abc\n'
                if argv[1] == 'show':
                    assert '--format' in argv and 'json' in argv
                    return json.dumps({'name': 'unrdup-lab', 'revision': 'aa' * 32,
                                       'observed': {'generation': 1, 'adopted': True,
                                                    'budgets': [{'incarnation': 'bb' * 32,
                                                                 'available': True, 'fanout_ready': True}],
                                                    'counters': []}}).encode()
            raise AssertionError(argv)
        with patch.object(setup.subprocess, 'check_output', side_effect=fake):
            setup.publish()
            setup.wait_l3b_adopted('l3b-lab')
            setup.wait_unrdup_adopted('unrdup-lab')
        check_wait(setup, setup.wait_l3b_adopted)
        check_permanent(setup.wait_unrdup_adopted)
        text = pathlib.Path(setup.UNRDUP_CONFIG).read_text()
        for tag in ('svc', 'vs', 'mod'):
            assert base64.b64decode(ident(tag)).hex() in text
        assert 'ingress: "01:00.0"' in text and 'fanout_burst: 1' in text
`)
	command.Dir = "."
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("lab setup scripts: %v\n%s", err, output)
	}
}
