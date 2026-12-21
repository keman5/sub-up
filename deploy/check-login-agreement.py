#!/usr/bin/env python3
import json
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
TARGETS = {
    'a1': 'ap1.upit.top',
    '3dbooks': 'api.3dbooks.top',
    'upit': 'sub2api.upit.top',
    'main': 'api.upit.top',
}


def check(target):
    expected = json.loads((ROOT / 'tools/fork-maintenance/production-state/login-agreement.json').read_text())
    result = subprocess.check_output([
        'curl', '-fsS', '--retry', '3', '--max-time', '20',
        'https://' + TARGETS[target] + '/api/v1/settings/public',
    ], text=True)
    data = json.loads(result)['data']
    different = [key for key, value in expected.items() if data.get(key) != value]
    if different:
        raise ValueError(target + ': login agreement differs: ' + ', '.join(different))
    print(target + ': login agreement verified')


def main(args):
    targets = args or list(TARGETS)
    if any(target not in TARGETS for target in targets):
        raise ValueError('Unknown login agreement target')
    for target in targets:
        check(target)


if __name__ == '__main__':
    try:
        main(sys.argv[1:])
    except (ValueError, KeyError, subprocess.CalledProcessError) as error:
        print(str(error), file=sys.stderr)
        sys.exit(1)
