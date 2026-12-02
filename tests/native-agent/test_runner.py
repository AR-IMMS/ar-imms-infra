"""Offline helper tests. These are not a substitute for real D03 acceptance."""
import io
import json
import tempfile
import time
import unittest
import urllib.error
from pathlib import Path
from unittest.mock import Mock, patch

import run
import support


class HelperTests(unittest.TestCase):
    def test_refresh_before_mutation(self):
        def tokens(prefix):
            return {'data': {'access_token': prefix + '-access', 'refresh_token': prefix + '-refresh',
                             'expires_in': 3600, 'must_change_password': False}}
        with patch('support.json_request', side_effect=[tokens('first'), tokens('new'), {'data': {'ok': True}}]) as req:
            core = support.Core('admin', 'password')
            core.expiry = time.monotonic() - 1
            self.assertEqual(core.call('/fleet/invitations', method='POST', body={'node_id': 'n'}, expected=201), {'ok': True})
            self.assertEqual(req.call_args_list[1].kwargs['body'], {'refresh_token': 'first-refresh'})
            self.assertEqual(req.call_args_list[2].kwargs['token'], 'new-access')
            core.close()
            self.assertIsNone(core.token)

    def test_mutation_failure_not_retried(self):
        with patch.object(support.OPENER, 'open', side_effect=urllib.error.URLError('network')) as request:
            with self.assertRaises(support.Failure):
                support.request('http://127.0.0.1/x', method='POST', body={'a': 1})
            self.assertEqual(request.call_count, 1)

    def test_wait_transient_then_ready(self):
        probe = Mock(side_effect=[support.NotReady('pending'), None, 'ready'])
        self.assertEqual(support.wait('ready', probe, seconds=1, interval=0), 'ready')

    def test_wait_does_not_mask_invariant_failure(self):
        probe = Mock(side_effect=support.Failure('identity mismatch'))
        with self.assertRaisesRegex(support.Failure, 'identity mismatch'):
            support.wait('bad', probe, interval=0)
        self.assertEqual(probe.call_count, 1)

    def test_metrics_filter(self):
        text = ('# HELP otelcol_exporter_sent_metric_points ...\n'
                'otelcol_exporter_sent_metric_points{exporter="otlphttp/gateway"} 42\n'
                'otelcol_exporter_send_failed_metric_points{exporter="otlphttp/gateway"} 7\n'
                'otelcol_exporter_sent_metric_points{exporter="debug"} 99\n')
        with patch('support.request', return_value=text.encode()):
            self.assertEqual(support.counters(), {'sent': 42, 'send_failed': 7})

    def test_invitation_not_persisted_as_evidence(self):
        core = Mock()
        core.call.return_value = {'node_id': 'n', 'status': 'PENDING', 'invitation_id': 'i',
                                  'operation_id': 'o', 'invitation_token': 'private'}
        record = Mock()
        self.assertEqual(run.invitation(core, 'n', record), 'private')
        self.assertNotIn('private', repr(record.call_args_list))
        self.assertEqual(core.call.call_args.kwargs['expected'], 201)

    def test_native_enroll_pipes_secret_not_arguments(self):
        with patch('run.invitation', return_value='secret'), patch('run.command', return_value='Fleet enrollment active: agent=a node=n credential=c') as cmd:
            self.assertEqual(run.enroll('agent.exe', 'ca.crt', Mock(), 'n', Mock(), again=True), ('a', 'c'))
            self.assertNotIn('secret', cmd.call_args.args[0])
            self.assertEqual(cmd.call_args.kwargs['secret'], 'secret\n')
            self.assertIn('--re-enroll', cmd.call_args.args[0])
            self.assertIn('--invitation-stdin', cmd.call_args.args[0])

    def test_unlink_stops_on_rejected(self):
        core = Mock()
        core.call.side_effect = [{'operation_id': 'o', 'binding_id': 'b'}, {'status': 'REJECTED'}]
        with self.assertRaisesRegex(support.Failure, 'attention'):
            run.unlink(core, 'b', Mock())
        self.assertEqual(core.call.call_count, 2)

    def test_unlink_exact_receipt(self):
        core = Mock()
        core.call.side_effect = [{'operation_id': 'o', 'binding_id': 'b'}, {'status': 'COMPLETED'},
                                 {'status': 'revoked', 'revocation_operation_id': 'wrong'}]
        with self.assertRaisesRegex(support.Failure, 'Wrong revocation'):
            run.unlink(core, 'b', Mock())

    def test_existing_agent_mismatch_never_unlinks_or_uninstalls(self):
        with tempfile.TemporaryDirectory() as tmp:
            data = Path(tmp); (data / 'state.db').touch()
            agent = '3f11d1b8-1bc3-4547-bcb1-db9ce642cdbd'
            core = Mock(); core.call.return_value = {'installation_id': agent, 'node': {'id': 'other'}}
            with patch('run.service_exists', return_value=True), patch('run.status', return_value={'environmentEvidence': {'agent_id': agent}}), patch('run.command') as command:
                with self.assertRaisesRegex(support.Failure, 'explicitly authorized'):
                    run.clean_existing(core, 'agent.exe', data, data, 'target', Mock())
                command.assert_not_called()
                self.assertEqual(core.call.call_count, 1)

    def test_otlp_probe_rejects_wrong_http_status(self):
        err = urllib.error.HTTPError('https://127.0.0.1:14319/v1/metrics', 503, 'down', {}, io.BytesIO(b''))
        opener = Mock(); opener.open.side_effect = err
        with patch('support.ssl.create_default_context'), patch('support.urllib.request.HTTPSHandler'), patch('support.urllib.request.build_opener', return_value=opener):
            with self.assertRaisesRegex(support.Failure, 'expected HTTP 401, got 503'):
                support.otlp_auth_probe('ca.crt', 'private', 401)

    def test_evidence_write(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / 'evidence.json'
            support.save_evidence(path, {'status': 'PASS'})
            self.assertEqual(json.loads(path.read_text()), {'status': 'PASS'})
            self.assertFalse(path.with_suffix('.tmp').exists())


if __name__ == '__main__':
    unittest.main()
