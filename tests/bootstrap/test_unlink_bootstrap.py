"""The official unlink flag must not break one-shot migration/seed contexts."""
import sys
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / 'scripts/lib'))
import deployment


class UnlinkBootstrapTests(unittest.TestCase):
    def test_one_shot_commands_disable_only_their_unlink_gate(self):
        with patch.object(deployment, 'compose') as compose, \
                patch.object(deployment, 'restate_identity'), \
                patch.object(deployment, 'build_ingress'), \
                patch.object(deployment, 'register') as reg, patch.object(deployment, 'smoke'):
            deployment.start(Path('.'), {'RESTATE_ADMIN_HOST_PORT': '9070'}, {}, {})
            runs = [x.args for x in compose.call_args_list if 'run' in x.args]
            self.assertEqual(len(runs), 2)
            for args in runs:
                self.assertIn('FLEET_UNLINK_API_ENABLED=false', args)
                self.assertIn('RESTATE_HOST_ENABLED=false', args)
                self.assertIn('INCIDENT_AUTO_INVESTIGATION_ENABLED=false', args)
            # The long-running Core startup still uses the normal overlay.
            live = [x.args for x in compose.call_args_list if 'up' in x.args and 'core-backend' in x.args]
            self.assertEqual(len(live), 1)
            self.assertNotIn('FLEET_UNLINK_API_ENABLED=false', live[0])
            core_reg = next(c.args[2] for c in reg.call_args_list if c.args[1] == 'http://core-backend:9080')
            self.assertEqual(core_reg['IncidentInvestigationIngress'], True)
            self.assertEqual(core_reg['IncidentInvestigationWorkflow'], False)
