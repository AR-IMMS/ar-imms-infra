"""Bootstrap orchestration starts NATS and registers only Incidents Restate services."""
import sys
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / 'scripts/lib'))
import deployment


class UnlinkBootstrapTests(unittest.TestCase):
    def test_one_shot_commands_and_incidents_only_restate_registration(self):
        with patch.object(deployment, 'compose') as compose, \
                patch.object(deployment, 'restate_identity'), \
                patch.object(deployment, 'build_ingress'), \
                patch.object(deployment, 'register') as reg, patch.object(deployment, 'smoke'):
            deployment.start(Path('.'), {'RESTATE_ADMIN_HOST_PORT': '9070'}, {}, {})
            infra_up = [x.args for x in compose.call_args_list if 'up' in x.args and 'nats' in x.args]
            self.assertEqual(len(infra_up), 1)
            runs = [x.args for x in compose.call_args_list if 'run' in x.args]
            self.assertEqual(len(runs), 2)
            for args in runs:
                self.assertIn('RESTATE_HOST_ENABLED=false', args)
                self.assertIn('INCIDENT_AUTO_INVESTIGATION_ENABLED=false', args)
                self.assertNotIn('FLEET_UNLINK_API_ENABLED=false', args)
            registered_uris = [c.args[1] for c in reg.call_args_list]
            self.assertEqual(registered_uris, ['http://core-backend:9080'])
            core_reg = reg.call_args_list[0].args[2]
            self.assertEqual(core_reg, {
                'IncidentInvestigationIngress': True,
                'IncidentInvestigationWorkflow': False,
                'SchedulingOrchestrationIngress': True,
                'MaintenanceWindowWorkflow': False,
                'PmScheduleWorkflow': False,
                'ProactiveSchedulingScanWorkflow': False,
            })
