"""Run the owner-death fixture against the current sources without production hooks."""

import json
from pathlib import Path
import subprocess
import tempfile


package = Path(__file__).resolve().parents[1]
cuts = {
    'module_publisher.go': {
        'table.Table.Head.Store(front)': 'head',
        'atomic.StoreUint32(&workers[idx].Get().GrowthFence, growthRequested)': 'first-request',
    },
    'retirement_v2.go': {
        'table.Table.Stale.Store(front.Next.Load())': 'stale',
        'front.Next.Store(nil)': 'unlinked',
        'shm.UnlockSpin(&control.AgentLock.Locked)\n\tstatemap.FreeLayer': None,
        'statemap.FreeLayer(&table.CpObject.Entity.MemoryContext, stale)': 'freed',
        'table.Table.Stale.Store(nil)': 'before-live',
        'atomic.StoreUint32(&table.Retirement, objectshm.LayerLive)': 'after-live',
    },
}

with tempfile.TemporaryDirectory() as temporary:
    replacements = {}
    for name, points in cuts.items():
        source = (package / name).read_text()
        for anchor, point in points.items():
            if source.count(anchor) != 1:
                raise ValueError(f'{name}: expected exactly one cut at {anchor}')
            if point is None:
                replacement = anchor.replace('\n', '\n\tGrowthDeathPoint("claimed")\n')
            else:
                replacement = f'{anchor}\nGrowthDeathPoint("{point}")'
            source = source.replace(anchor, replacement)
        if name == 'module_publisher.go':
            source += '\nvar GrowthDeathPoint = func(string) {}\n'
        target = Path(temporary) / name
        target.write_text(source)
        replacements[str(package / name)] = str(target)
    overlay = Path(temporary) / 'overlay.json'
    overlay.write_text(json.dumps({'Replace': replacements}))
    test = 'Test_ModulePublisher_GrowthOwnerDeath'
    expected = {'settled', 'claimed'} | {point for points in cuts.values() for point in points.values() if point}
    with subprocess.Popen(['go', 'test', '-overlay', str(overlay), '-tags=l3b_death',
                           '-timeout=90s', '-count=1', '-json', f'-run=^{test}$', '.'],
                          cwd=package, stdout=subprocess.PIPE, text=True) as process:
        for line in process.stdout:
            event = json.loads(line)
            print(event.get('Output', ''), end='')
            if event['Action'] == 'pass' and event.get('Test', '').startswith(test + '/'):
                expected.discard(event['Test'].split('/', 1)[1])
        if process.wait() or expected:
            raise SystemExit(f'owner-death test failed; missing passes: {sorted(expected)}')
