import contextlib
import importlib.util
import io
import json
import unittest
from pathlib import Path
from unittest.mock import patch

path = Path(__file__).resolve().parents[1] / 'check-login-agreement.py'
spec = importlib.util.spec_from_file_location('login_agreement', path)
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)


class LoginAgreementTest(unittest.TestCase):
    def test_checks_public_state_and_rejects_mismatch(self):
        expected = json.loads((module.ROOT / 'tools/fork-maintenance/production-state/login-agreement.json').read_text())
        with patch.object(module.subprocess, 'check_output', return_value=json.dumps({'data': expected})) as fetch:
            with contextlib.redirect_stdout(io.StringIO()):
                module.check('upit')
            self.assertIn('https://sub2api.upit.top/api/v1/settings/public', fetch.call_args.args[0])
        changed = dict(expected, login_agreement_enabled=not expected['login_agreement_enabled'])
        with patch.object(module.subprocess, 'check_output', return_value=json.dumps({'data': changed})):
            with self.assertRaisesRegex(ValueError, 'login_agreement_enabled'):
                module.check('upit')

    def test_rejects_unknown_target_before_fetch(self):
        with patch.object(module.subprocess, 'check_output') as fetch:
            with self.assertRaises(ValueError):
                module.main(['test'])
            fetch.assert_not_called()


if __name__ == '__main__':
    unittest.main()
