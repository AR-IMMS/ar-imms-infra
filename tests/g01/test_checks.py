"""Pure helper regressions; never use real services or mutate a host."""
import unittest
from unittest.mock import patch, Mock

import run  # registers existing D03 helpers without executing its main
import checks
from support import Failure


class CursorTests(unittest.TestCase):
    def test_cursor_is_forwarded_and_encoded(self):
        first = {'data': [{'id': 'one'}], 'pagination': {'type': 'cursor', 'next_cursor': 'fleet:a+b'}}
        second = {'data': [{'id': 'two'}], 'pagination': {'type': 'cursor', 'next_cursor': None}}
        with patch.object(checks, 'envelope', side_effect=[first, second]) as call:
            self.assertEqual(checks.pages(Mock(), '/fleet/asset-associations', agent_id='a'), [{'id': 'one'}, {'id': 'two'}])
            self.assertIn('cursor=fleet%3Aa%2Bb', call.call_args_list[1].args[1])
            self.assertIn('limit=1', call.call_args_list[1].args[1])

    def test_repeated_cursor_fails(self):
        row = {'data': [{'id': 'one'}], 'pagination': {'type': 'cursor', 'next_cursor': 'repeat'}}
        with patch.object(checks, 'envelope', return_value=row):
            with self.assertRaises(Failure):
                checks.pages(Mock(), '/fleet/agents')

    def test_invalid_page_size_fails(self):
        row = {'data': [1, 2], 'pagination': {'type': 'cursor', 'next_cursor': None}}
        with patch.object(checks, 'envelope', return_value=row):
            with self.assertRaises(Failure):
                checks.pages(Mock(), '/fleet/agents')

    def test_audit_page_size_key(self):
        row = {'data': [], 'pagination': {'type': 'cursor', 'next_cursor': None}}
        with patch.object(checks, 'envelope', return_value=row) as call:
            self.assertEqual(checks.pages(Mock(), '/audit/events', size_key='page_size', size=10), [])
            self.assertIn('page_size=10', call.call_args.args[1])


class StatusTests(unittest.TestCase):
    def test_offline_is_not_revoked(self):
        with patch.object(checks, 'detail', return_value={'trust_status': 'ACTIVE', 'connectivity': {'status': 'OFFLINE'}}):
            self.assertIsNotNone(checks.offline(Mock(), 'a', 'ACTIVE'))
            with self.assertRaises(Failure):
                checks.offline(Mock(), 'a', 'REVOKED')

    def test_timestamp_offset(self):
        self.assertEqual(checks.timestamp('2026-12-08T01:57:37Z'), checks.timestamp('2026-12-08T08:57:37+07:00'))


if __name__ == '__main__':
    unittest.main()
