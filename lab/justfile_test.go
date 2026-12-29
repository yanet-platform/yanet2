package lab_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yanet-platform/yanet2/lab"
)

func TestLabRecipePreservesArguments(t *testing.T) {
	just, err := exec.LookPath("just")
	if err != nil {
		t.Skip("just is not installed")
	}

	binDirectory := t.TempDir()
	fakeGo := filepath.Join(binDirectory, "go")
	if err := os.WriteFile(fakeGo, []byte("#!/bin/sh\nprintf '<%s>\\n' \"$@\"\n"), 0o755); err != nil {
		t.Fatalf("write fake go: %v", err)
	}

	args := []string{
		"--justfile", "../Justfile", "lab",
		"exec", "--", "printf", "value with spaces; echo HOST_INJECTION",
		"$HOME", "single'quote",
	}
	command := exec.Command(just, args...)
	command.Env = append(os.Environ(), "PATH="+binDirectory+string(os.PathListSeparator)+os.Getenv("PATH"))
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("run lab recipe: %v\n%s", err, output)
	}

	want := strings.Join([]string{
		"<run>",
		"<./cmd/yanet-lab>",
		"<exec>",
		"<-->",
		"<printf>",
		"<value with spaces; echo HOST_INJECTION>",
		"<$HOME>",
		"<single'quote>",
		"",
	}, "\n")
	if string(output) != want {
		t.Fatalf("output = %q, want %q", output, want)
	}
}

func Test_FiveReals_LiveManifest(t *testing.T) {
	if _, err := lab.LoadManifest("scenarios/l3b-five-reals/live.yaml"); err != nil {
		t.Fatal(err)
	}
}

// Test_FiveReals_Walkthrough verifies that incomplete measurements fail the demo.
func Test_FiveReals_Walkthrough(t *testing.T) {
	for _, tool := range []string{"python3", "bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	if err := exec.Command("bash", "-c", "((BASH_VERSINFO[0] >= 4))").Run(); err != nil {
		t.Skip("the walkthrough requires Bash 4+")
	}
	command := exec.Command("python3", "-B", "scenarios/l3b-five-reals/test_demo.py")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("run walkthrough tests: %v\n%s", err, output)
	}
}

// Test_FiveReals_V2Arguments verifies that publication and administrative updates use the current membership and real incarnation.
func Test_FiveReals_V2Arguments(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	command := exec.Command(python, "-B", "-c", `
import demo, json
from unittest.mock import patch

bindings = []
def run(argv, *, timeout=None):
    binary, version, action, subcommand, *args = argv
    assert binary.endswith('/yanet-cli-l3b') and version == 'v2'
    if action == 'prepare-create':
        return json.dumps({'permit': args[0] + '==', 'valid_for_ms': 1, 'planned_incarnation': f'id-{args[0]}='})
    if action == 'service':
        assert subcommand == 'get'
        return json.dumps(dict(accepted=dict(incarnation='id-l3b-demo='), source='lab', key='http', revision='1', policy_mode='rules', policy_token='acl='))
    if action == 'vs' and subcommand == 'list':
        assert args[args.index('--parent-incarnation') + 1] == 'id-l3b-demo='
        return json.dumps(dict(complete=True, members=sorted(bindings, key=lambda member: member['name']), membership_revision='rev='))
    name = args[args.index('--name') + 1]
    if subcommand == 'create':
        assert args[args.index('--permit') + 1] == name + '=='
    if '--file' in args:
        with open(args[args.index('--file') + 1]) as f:
            data = json.load(f)
        if subcommand == 'set-real-state':
            assert timeout is not None and 0 < timeout <= 10
            assert args[args.index('--expected-token') + 1] == 'fresh=='
            assert data['targets'] == [{'real': {'destination': '192.0.2.15', 'incarnation': 'fifth='}, 'enabled': False}]
        elif action == 'vs':
            assert data['parent'] == {'name':'l3b-demo', 'incarnation':'id-l3b-demo='}
            assert len(data['reals']['members']) == 5
            bindings.append(dict(name=name, incarnation='id-' + name + '=', token='tok=', retiring=False))
        else:
            assert action == 'module-config' and len(bindings) == 3 and data == dict(services=dict(members=[dict(
                service=dict(name='l3b-demo', incarnation='id-l3b-demo='), membership_revision='rev=')]))
    return '{"message":"accepted"}'

with patch('subprocess.check_output', side_effect=run) as calls, patch('demo.health') as health:
    demo.publish()
    assert calls.call_count == 10 and health.call_count == 3
    rows = [{'real': {'key': {'destination_address': 'wAACDw=='}, 'incarnation': 'fifth='}}]
    with patch('demo.status', return_value={'accepted_token':'fresh==', 'reals':rows}):
        demo.state('l3b-demo', '192.0.2.15', False)
    assert calls.call_count == 11

rows[0].update(configured_weight=1, assignment_id='assignment', token='fresh', sequence='7')
page = {'vs': {'name':'l3b-demo'}, 'reals':rows}
with patch('demo.status', return_value=page), patch('demo.rpc') as rpc, patch('subprocess.check_output') as probe:
    rpc.side_effect = [{'states':rows, 'end':{'complete':True}}, {'results':[{'targets':[{'token':'new'}]}]}]
    probe.return_value = 'real-5 (127.0.0.1:18085)\n'
    demo.health('l3b-demo')
    listed, submitted = rpc.call_args_list
    assert listed.args == ('ListRealServerStates',) and listed.kwargs['vs'] == page['vs']
    assert submitted.args == ('BatchUpdateRealServerState',)
    target, = submitted.kwargs['groups'][0]['targets']
    assert target['real'] == rows[0]['real'] and target['expected_token'] == 'fresh'
    assert target['enabled'] and target['sequence'] == 8 and target['weight'] == 1
`)
	command.Dir = "scenarios/l3b-five-reals"
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("five-reals CLI arguments: %v\n%s", err, output)
	}
}
