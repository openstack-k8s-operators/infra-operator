"""
Heartbeat detection tests for InstanceHA.

Tests for compute node heartbeat functionality:
- HBV2 packet parsing with HMAC-SHA256 (_resolve_hostname_packet)
- Heartbeat filtering logic (_filter_reachable_hosts)
- Heartbeat port configuration (get_heartbeat_port)
- Heartbeat lock concurrency
"""

import hmac as hmac_mod
import os
import unittest
import time
import struct
import threading
import logging
from unittest.mock import Mock, patch
from collections import defaultdict

logging.getLogger().setLevel(logging.CRITICAL)

from conftest import make_mock_config  # noqa: F401
import instanceha

logging.getLogger().setLevel(logging.CRITICAL)


_TEST_HMAC_KEY = b'\x01' * 32


class TestResolveHostnamePacket(unittest.TestCase):
    """Test _resolve_hostname_packet hostname extraction from HBV2 UDP packets."""

    def _make_packet(self, hostname_bytes):
        payload = struct.pack('!I', instanceha.HEARTBEAT_MAGIC_NUMBER)
        payload += struct.pack('!Q', int(time.time()))
        payload += hostname_bytes
        payload += hmac_mod.new(_TEST_HMAC_KEY, payload, 'sha256').digest()
        return payload

    def test_valid_hostname(self):
        data = self._make_packet(b'compute-01')
        result = instanceha._resolve_hostname_packet(data, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[_TEST_HMAC_KEY])
        self.assertEqual(result, 'compute-01')

    def test_valid_fqdn_extracts_short_name(self):
        data = self._make_packet(b'compute-01.example.com')
        result = instanceha._resolve_hostname_packet(data, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[_TEST_HMAC_KEY])
        self.assertEqual(result, 'compute-01')

    def test_invalid_utf8(self):
        data = self._make_packet(b'\xff\xfe\xfd\xfc')
        result = instanceha._resolve_hostname_packet(data, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[_TEST_HMAC_KEY])
        self.assertIsNone(result)

    def test_empty_hostname(self):
        payload = struct.pack('!I', instanceha.HEARTBEAT_MAGIC_NUMBER)
        payload += struct.pack('!Q', int(time.time()))
        payload += hmac_mod.new(_TEST_HMAC_KEY, payload, 'sha256').digest()
        result = instanceha._resolve_hostname_packet(payload, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[_TEST_HMAC_KEY])
        self.assertIsNone(result)

    def test_hostname_too_long(self):
        long_name = b'a' * (instanceha.USERNAME_MAX_LENGTH + 1)
        data = self._make_packet(long_name)
        result = instanceha._resolve_hostname_packet(data, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[_TEST_HMAC_KEY])
        self.assertIsNone(result)

    def test_hostname_max_length_accepted(self):
        name = b'a' * instanceha.USERNAME_MAX_LENGTH
        data = self._make_packet(name)
        result = instanceha._resolve_hostname_packet(data, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[_TEST_HMAC_KEY])
        self.assertIsNotNone(result)

    def test_invalid_hostname_characters(self):
        data = self._make_packet(b'host; rm -rf /')
        result = instanceha._resolve_hostname_packet(data, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[_TEST_HMAC_KEY])
        self.assertIsNone(result)

    def test_null_padded_hostname(self):
        data = self._make_packet(b'compute-01\x00\x00\x00')
        result = instanceha._resolve_hostname_packet(data, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[_TEST_HMAC_KEY])
        self.assertEqual(result, 'compute-01')

    def test_hostname_with_underscores(self):
        data = self._make_packet(b'compute_node_01')
        result = instanceha._resolve_hostname_packet(data, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[_TEST_HMAC_KEY])
        self.assertEqual(result, 'compute_node_01')

    def test_bad_hmac_rejected(self):
        data = self._make_packet(b'compute-01')
        bad_key = b'\x02' * 32
        result = instanceha._resolve_hostname_packet(data, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[bad_key])
        self.assertIsNone(result)

    def test_current_key_accepted_in_dual_key_list(self):
        """Current key (first in list) validates the packet."""
        current_key = b'\x01' * 32
        previous_key = b'\x02' * 32
        data = self._make_packet(b'compute-01')  # signed with _TEST_HMAC_KEY == current_key
        result = instanceha._resolve_hostname_packet(
            data, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[current_key, previous_key])
        self.assertEqual(result, 'compute-01')

    def test_previous_key_accepted_during_rotation(self):
        """Previous key (second in list) still validates — critical for rotation window."""
        current_key = b'\x03' * 32
        previous_key = _TEST_HMAC_KEY  # packet was signed with this key
        data = self._make_packet(b'compute-01')
        result = instanceha._resolve_hostname_packet(
            data, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[current_key, previous_key])
        self.assertEqual(result, 'compute-01')

    def test_unknown_key_rejected_with_dual_keys(self):
        """Packet signed with a key not in the key list is rejected."""
        key_a = b'\x03' * 32
        key_b = b'\x04' * 32
        data = self._make_packet(b'compute-01')  # signed with _TEST_HMAC_KEY, neither key_a nor key_b
        result = instanceha._resolve_hostname_packet(
            data, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[key_a, key_b])
        self.assertIsNone(result)

    def test_no_hmac_keys_rejects_valid_packet(self):
        """A valid packet is rejected when no HMAC keys are configured."""
        data = self._make_packet(b'compute-01')
        result = instanceha._resolve_hostname_packet(
            data, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=None)
        self.assertIsNone(result)

    def test_empty_hmac_keys_rejects_valid_packet(self):
        """A valid packet is rejected when HMAC key list is empty."""
        data = self._make_packet(b'compute-01')
        result = instanceha._resolve_hostname_packet(
            data, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[])
        self.assertIsNone(result)

    def test_stale_timestamp_rejected(self):
        payload = struct.pack('!I', instanceha.HEARTBEAT_MAGIC_NUMBER)
        payload += struct.pack('!Q', int(time.time()) - 700)
        payload += b'compute-01'
        payload += hmac_mod.new(_TEST_HMAC_KEY, payload, 'sha256').digest()
        result = instanceha._resolve_hostname_packet(payload, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[_TEST_HMAC_KEY])
        self.assertIsNone(result)

    def test_future_timestamp_rejected(self):
        payload = struct.pack('!I', instanceha.HEARTBEAT_MAGIC_NUMBER)
        payload += struct.pack('!Q', int(time.time()) + 120)
        payload += b'compute-01'
        payload += hmac_mod.new(_TEST_HMAC_KEY, payload, 'sha256').digest()
        result = instanceha._resolve_hostname_packet(payload, ('10.0.0.1', 12345), 'Heartbeat', hmac_keys=[_TEST_HMAC_KEY])
        self.assertIsNone(result)


class TestHeartbeatMetrics(unittest.TestCase):
    def setUp(self):
        self.service = instanceha.InstanceHAService(make_mock_config(CHECK_HEARTBEAT=True, HEARTBEAT_TIMEOUT=120))
        self.service.heartbeat_listener_start_time = 100
        self.service.heartbeat_hosts_timestamp.update({'healthy': 295, 'stale': 179})
        instanceha._prune_heartbeat_metrics(set())

    def tearDown(self):
        instanceha._prune_heartbeat_metrics(set())
        self.service.processing_executor.shutdown(wait=True)

    def value(self, host):
        return next(
            (sample.value for metric in instanceha.HEARTBEAT_PRESENT.collect()
             for sample in metric.samples if sample.labels.get('host') == host), None)

    @patch('instanceha.time.monotonic', return_value=300)
    def test_present_missing_never_seen_and_removed(self, _):
        hosts = [Mock(host=name) for name in ('healthy.example.com', 'stale', 'never')]
        instanceha._update_heartbeat_metrics(self.service, hosts)
        self.assertEqual(self.value('healthy.example.com'), 1)
        self.assertEqual(self.value('stale'), 0)
        self.assertEqual(self.value('never'), 0)
        instanceha._update_heartbeat_metrics(self.service, hosts[:1])
        self.assertIsNone(self.value('stale'))
        self.assertIsNone(self.value('never'))

    @patch('instanceha.time.monotonic', return_value=200)
    def test_grace_period_and_disabled_do_not_emit(self, _):
        instanceha.HEARTBEAT_PRESENT.labels(host='old').set(1)
        instanceha._update_heartbeat_metrics(self.service, [Mock(host='never')])
        self.assertIsNone(self.value('old'))
        self.assertIsNone(self.value('never'))
        self.service.config = make_mock_config(CHECK_HEARTBEAT=False)
        instanceha.HEARTBEAT_PRESENT.labels(host='old').set(1)
        instanceha._update_heartbeat_metrics(self.service, [Mock(host='never')])
        self.assertIsNone(self.value('old'))


class TestFilterReachableHosts(unittest.TestCase):
    """Test _filter_reachable_hosts heartbeat filtering logic."""

    def setUp(self):
        self.service = instanceha.InstanceHAService(make_mock_config())
        self.service.heartbeat_hosts_timestamp.clear()

    def _make_compute_svc(self, hostname):
        svc = Mock()
        svc.host = f'{hostname}.example.com'
        return svc

    def test_empty_compute_nodes(self):
        unreachable, skipped, _ = instanceha._filter_reachable_hosts(self.service, [])
        self.assertEqual(unreachable, [])
        self.assertEqual(skipped, [])

    def test_grace_period_listener_not_started(self):
        """All hosts bypass filtering when listener hasn't started yet."""
        self.service.heartbeat_listener_start_time = 0.0
        svc = self._make_compute_svc('compute-01')

        unreachable, skipped, _ = instanceha._filter_reachable_hosts(self.service, [svc])
        self.assertEqual(len(unreachable), 1)
        self.assertEqual(len(skipped), 0)

    def test_grace_period_listener_too_young(self):
        """All hosts bypass filtering when listener started less than HEARTBEAT_TIMEOUT ago."""
        self.service.heartbeat_listener_start_time = time.monotonic() - 10  # 10s ago, timeout is 120s

        svc = self._make_compute_svc('compute-01')
        self.service.heartbeat_hosts_timestamp['compute-01'] = time.monotonic() - 5

        unreachable, skipped, _ = instanceha._filter_reachable_hosts(self.service, [svc])
        # During grace period, all hosts pass through unfiltered
        self.assertEqual(len(unreachable), 1)
        self.assertEqual(len(skipped), 0)

    def test_recent_heartbeat_skips_fencing(self):
        """Host with recent heartbeat is skipped (not fenced)."""
        self.service.heartbeat_listener_start_time = time.monotonic() - 300  # Well past grace period

        svc = self._make_compute_svc('compute-01')
        self.service.heartbeat_hosts_timestamp['compute-01'] = time.monotonic() - 30  # 30s ago, within 120s timeout

        unreachable, skipped, _ = instanceha._filter_reachable_hosts(self.service, [svc])
        self.assertEqual(len(unreachable), 0)
        self.assertEqual(len(skipped), 1)
        self.assertEqual(skipped[0].host, 'compute-01.example.com')

    def test_stale_heartbeat_allows_fencing(self):
        """Host with stale heartbeat (older than timeout) is fenced."""
        self.service.heartbeat_listener_start_time = time.monotonic() - 300

        svc = self._make_compute_svc('compute-01')
        self.service.heartbeat_hosts_timestamp['compute-01'] = time.monotonic() - 200  # 200s ago, beyond 120s timeout

        unreachable, skipped, _ = instanceha._filter_reachable_hosts(self.service, [svc])
        self.assertEqual(len(unreachable), 1)
        self.assertEqual(len(skipped), 0)

    def test_no_heartbeat_entry_allows_fencing(self):
        """Host with no heartbeat entry at all is fenced."""
        self.service.heartbeat_listener_start_time = time.monotonic() - 300

        svc = self._make_compute_svc('compute-01')
        # No entry in heartbeat_hosts_timestamp

        unreachable, skipped, _ = instanceha._filter_reachable_hosts(self.service, [svc])
        self.assertEqual(len(unreachable), 1)
        self.assertEqual(len(skipped), 0)

    def test_mixed_hosts(self):
        """Test with a mix of reachable and unreachable hosts."""
        self.service.heartbeat_listener_start_time = time.monotonic() - 300

        svcs = [self._make_compute_svc(f'compute-{i:02d}') for i in range(5)]

        # compute-00 and compute-02 have recent heartbeats
        self.service.heartbeat_hosts_timestamp['compute-00'] = time.monotonic() - 10
        self.service.heartbeat_hosts_timestamp['compute-02'] = time.monotonic() - 50
        # compute-01 has stale heartbeat
        self.service.heartbeat_hosts_timestamp['compute-01'] = time.monotonic() - 200
        # compute-03 and compute-04 have no heartbeat entries

        unreachable, skipped, _ = instanceha._filter_reachable_hosts(self.service, svcs)
        self.assertEqual(len(unreachable), 3)  # compute-01, compute-03, compute-04
        self.assertEqual(len(skipped), 2)  # compute-00, compute-02

        skipped_hostnames = {s.host for s in skipped}
        self.assertIn('compute-00.example.com', skipped_hostnames)
        self.assertIn('compute-02.example.com', skipped_hostnames)


class TestHeartbeatCliffDetection(unittest.TestCase):
    """Tests for heartbeat cliff detection logic in _filter_reachable_hosts."""

    def setUp(self):
        self.config = instanceha.ConfigManager()
        self.service = instanceha.InstanceHAService(self.config)
        self.service.heartbeat_listener_start_time = time.monotonic() - 300

    def _make_svc(self, host):
        svc = Mock()
        svc.host = host
        return svc

    def _set_active_heartbeats(self, hostnames, age=10):
        now = time.monotonic()
        with self.service.heartbeat_lock:
            for h in hostnames:
                self.service.heartbeat_hosts_timestamp[h] = now - age

    def test_cliff_triggers_when_drop_exceeds_threshold(self):
        hosts = [f'compute-{i:02d}' for i in range(10)]
        self._set_active_heartbeats(hosts)
        self.service.heartbeat_previous_active_count = 10
        svcs = [self._make_svc(h) for h in hosts[:3]]
        with self.service.heartbeat_lock:
            self.service.heartbeat_hosts_timestamp.clear()
            for h in hosts[:2]:
                self.service.heartbeat_hosts_timestamp[h] = time.monotonic() - 10
        unreachable, skipped, _ = instanceha._filter_reachable_hosts(self.service, svcs)
        self.assertEqual(len(unreachable), 0)
        self.assertEqual(len(skipped), 3)

    def test_cliff_does_not_trigger_below_threshold(self):
        hosts = [f'compute-{i:02d}' for i in range(10)]
        self._set_active_heartbeats(hosts)
        self.service.heartbeat_previous_active_count = 10
        no_heartbeat_host = 'compute-99'
        svcs = [self._make_svc(no_heartbeat_host)]
        unreachable, skipped, _ = instanceha._filter_reachable_hosts(self.service, svcs)
        self.assertEqual(len(unreachable), 1)
        self.assertEqual(unreachable[0].host, no_heartbeat_host)

    def test_cliff_skipped_when_previous_active_below_minimum(self):
        hosts = ['compute-00', 'compute-01']
        self._set_active_heartbeats(hosts)
        self.service.heartbeat_previous_active_count = 2
        with self.service.heartbeat_lock:
            self.service.heartbeat_hosts_timestamp.clear()
        svcs = [self._make_svc(h) for h in hosts]
        unreachable, skipped, _ = instanceha._filter_reachable_hosts(self.service, svcs)
        self.assertEqual(len(unreachable), 2)

    def test_cliff_persists_across_cycles(self):
        """After cliff, previous_active_count stays at old value so cliff re-triggers."""
        hosts = [f'compute-{i:02d}' for i in range(10)]
        self._set_active_heartbeats(hosts)
        self.service.heartbeat_previous_active_count = 10
        with self.service.heartbeat_lock:
            self.service.heartbeat_hosts_timestamp.clear()
            self.service.heartbeat_hosts_timestamp['compute-00'] = time.monotonic() - 10
        svcs = [self._make_svc('compute-01')]
        instanceha._filter_reachable_hosts(self.service, svcs)
        self.assertEqual(self.service.heartbeat_previous_active_count, 10)
        unreachable, skipped, _ = instanceha._filter_reachable_hosts(self.service, svcs)
        self.assertEqual(len(skipped), 1)

    def test_previous_active_updated_when_no_cliff(self):
        hosts = [f'compute-{i:02d}' for i in range(5)]
        self._set_active_heartbeats(hosts)
        self.service.heartbeat_previous_active_count = 5
        svcs = [self._make_svc(hosts[0])]
        instanceha._filter_reachable_hosts(self.service, svcs)
        self.assertEqual(self.service.heartbeat_previous_active_count, 5)

    @patch('instanceha._emit_k8s_event')
    def test_cliff_increments_metric(self, _event):
        hosts = [f'compute-{i:02d}' for i in range(10)]
        self._set_active_heartbeats(hosts)
        self.service.heartbeat_previous_active_count = 10
        with self.service.heartbeat_lock:
            self.service.heartbeat_hosts_timestamp.clear()
        svcs = [self._make_svc(hosts[0])]
        before = instanceha.HEARTBEAT_CLIFF_TOTAL._value.get()
        instanceha._filter_reachable_hosts(self.service, svcs)
        after = instanceha.HEARTBEAT_CLIFF_TOTAL._value.get()
        self.assertEqual(after - before, 1)

    def test_cliff_threshold_boundary_exact_50_percent(self):
        hosts = [f'compute-{i:02d}' for i in range(10)]
        self._set_active_heartbeats(hosts)
        self.service.heartbeat_previous_active_count = 10
        with self.service.heartbeat_lock:
            self.service.heartbeat_hosts_timestamp.clear()
            for h in hosts[:5]:
                self.service.heartbeat_hosts_timestamp[h] = time.monotonic() - 10
        svcs = [self._make_svc(hosts[9])]
        unreachable, skipped, _ = instanceha._filter_reachable_hosts(self.service, svcs)
        self.assertEqual(len(unreachable), 0)
        self.assertEqual(len(skipped), 1)


class TestHeartbeatCliffExpiry(unittest.TestCase):
    """Tests for cliff detection expiry after HEARTBEAT_CLIFF_MAX_CYCLES."""

    def setUp(self):
        self.config = instanceha.ConfigManager()
        self.service = instanceha.InstanceHAService(self.config)
        self.service.heartbeat_listener_start_time = time.monotonic() - 300

    def _make_svc(self, host):
        svc = Mock()
        svc.host = host
        return svc

    def _set_active_heartbeats(self, hostnames, age=10):
        now = time.monotonic()
        with self.service.heartbeat_lock:
            for h in hostnames:
                self.service.heartbeat_hosts_timestamp[h] = now - age

    def _trigger_cliff(self, svcs):
        """Trigger one cliff detection cycle. Returns the result."""
        return instanceha._filter_reachable_hosts(self.service, svcs)

    @patch('instanceha._emit_k8s_event')
    def test_cliff_expires_after_max_cycles(self, _event):
        """After HEARTBEAT_CLIFF_MAX_CYCLES consecutive cliff detections, fencing proceeds."""
        hosts = [f'compute-{i:02d}' for i in range(10)]
        self._set_active_heartbeats(hosts)
        self.service.heartbeat_previous_active_count = 10
        # Kill all heartbeats to trigger cliff
        with self.service.heartbeat_lock:
            self.service.heartbeat_hosts_timestamp.clear()
        svcs = [self._make_svc('compute-99')]

        max_cycles = self.config.get_config_value('HEARTBEAT_CLIFF_MAX_CYCLES')  # default 3

        # Cycles 1 through max_cycles-1: cliff suppresses fencing
        for cycle in range(max_cycles - 1):
            unreachable, skipped, cliff = self._trigger_cliff(svcs)
            self.assertEqual(len(unreachable), 0, f"Cycle {cycle+1} should suppress fencing")
            self.assertTrue(cliff, f"Cycle {cycle+1} should report cliff_detected")
            self.assertEqual(self.service.heartbeat_consecutive_cliff_cycles, cycle + 1)

        # Cycle max_cycles: cliff expires, fencing proceeds
        unreachable, skipped, cliff = self._trigger_cliff(svcs)
        self.assertEqual(len(unreachable), 1, "After expiry, hosts should be fenced")
        self.assertFalse(cliff, "After expiry, cliff_detected should be False")

    @patch('instanceha._emit_k8s_event')
    def test_cliff_counter_resets_after_expiry(self, _event):
        """After cliff expiry, the consecutive counter resets to 0."""
        hosts = [f'compute-{i:02d}' for i in range(10)]
        self._set_active_heartbeats(hosts)
        self.service.heartbeat_previous_active_count = 10
        with self.service.heartbeat_lock:
            self.service.heartbeat_hosts_timestamp.clear()
        svcs = [self._make_svc('compute-99')]

        max_cycles = self.config.get_config_value('HEARTBEAT_CLIFF_MAX_CYCLES')
        for _ in range(max_cycles):
            self._trigger_cliff(svcs)

        self.assertEqual(self.service.heartbeat_consecutive_cliff_cycles, 0)

    @patch('instanceha._emit_k8s_event')
    def test_cliff_baseline_resets_after_expiry(self, _event):
        """After cliff expiry, previous_active_count is reset to current_active."""
        hosts = [f'compute-{i:02d}' for i in range(10)]
        self._set_active_heartbeats(hosts)
        self.service.heartbeat_previous_active_count = 10
        # Keep only 2 heartbeats alive
        with self.service.heartbeat_lock:
            self.service.heartbeat_hosts_timestamp.clear()
            self.service.heartbeat_hosts_timestamp['compute-00'] = time.monotonic() - 5
            self.service.heartbeat_hosts_timestamp['compute-01'] = time.monotonic() - 5
        svcs = [self._make_svc('compute-99')]

        max_cycles = self.config.get_config_value('HEARTBEAT_CLIFF_MAX_CYCLES')
        for _ in range(max_cycles):
            self._trigger_cliff(svcs)

        self.assertEqual(self.service.heartbeat_previous_active_count, 2)

    @patch('instanceha._emit_k8s_event')
    def test_cliff_counter_resets_on_non_cliff_cycle(self, _event):
        """A normal (non-cliff) cycle resets the consecutive counter to 0."""
        hosts = [f'compute-{i:02d}' for i in range(10)]
        self._set_active_heartbeats(hosts)
        self.service.heartbeat_previous_active_count = 10

        # Trigger one cliff cycle
        with self.service.heartbeat_lock:
            self.service.heartbeat_hosts_timestamp.clear()
        svcs = [self._make_svc('compute-99')]
        self._trigger_cliff(svcs)
        self.assertEqual(self.service.heartbeat_consecutive_cliff_cycles, 1)

        # Restore heartbeats — next cycle is not a cliff
        self._set_active_heartbeats(hosts)
        self.service.heartbeat_previous_active_count = 10
        svcs = [self._make_svc('compute-99')]
        self._trigger_cliff(svcs)
        self.assertEqual(self.service.heartbeat_consecutive_cliff_cycles, 0)

    @patch('instanceha._emit_k8s_event')
    def test_cliff_max_cycles_1_expires_immediately(self, _event):
        """With HEARTBEAT_CLIFF_MAX_CYCLES=1, cliff expires on the first detection."""
        original = self.service.config._config_map['HEARTBEAT_CLIFF_MAX_CYCLES']
        try:
            self.service.config._config_map['HEARTBEAT_CLIFF_MAX_CYCLES'] = instanceha.ConfigItem('int', 1, 1, 20)
            hosts = [f'compute-{i:02d}' for i in range(10)]
            self._set_active_heartbeats(hosts)
            self.service.heartbeat_previous_active_count = 10
            with self.service.heartbeat_lock:
                self.service.heartbeat_hosts_timestamp.clear()
            svcs = [self._make_svc('compute-99')]

            unreachable, skipped, cliff = self._trigger_cliff(svcs)
            self.assertEqual(len(unreachable), 1, "max_cycles=1 should expire immediately")
            self.assertFalse(cliff)
        finally:
            self.service.config._config_map['HEARTBEAT_CLIFF_MAX_CYCLES'] = original

    @patch('instanceha._emit_k8s_event')
    def test_cliff_expiry_emits_event(self, mock_event):
        """Cliff expiry emits a HeartbeatCliffExpired K8s event."""
        hosts = [f'compute-{i:02d}' for i in range(10)]
        self._set_active_heartbeats(hosts)
        self.service.heartbeat_previous_active_count = 10
        with self.service.heartbeat_lock:
            self.service.heartbeat_hosts_timestamp.clear()
        svcs = [self._make_svc('compute-99')]

        max_cycles = self.config.get_config_value('HEARTBEAT_CLIFF_MAX_CYCLES')
        for _ in range(max_cycles):
            self._trigger_cliff(svcs)

        event_calls = [c for c in mock_event.call_args_list if c[0][1] == 'HeartbeatCliffExpired']
        self.assertEqual(len(event_calls), 1)

    @patch('instanceha._emit_k8s_event')
    def test_cliff_partial_recovery_resets_counter(self, _event):
        """If heartbeats partially recover (no longer a cliff), counter resets even mid-sequence."""
        hosts = [f'compute-{i:02d}' for i in range(10)]
        self._set_active_heartbeats(hosts)
        self.service.heartbeat_previous_active_count = 10

        # Trigger 2 cliff cycles (one short of default max_cycles=3)
        with self.service.heartbeat_lock:
            self.service.heartbeat_hosts_timestamp.clear()
        svcs = [self._make_svc('compute-99')]
        self._trigger_cliff(svcs)
        self._trigger_cliff(svcs)
        self.assertEqual(self.service.heartbeat_consecutive_cliff_cycles, 2)

        # Partial recovery: 9 out of 10 heartbeats return (10% drop, below 50% threshold)
        # previous_active is still 10 (preserved during cliff), so 9/10 = 10% drop < 50%
        self._set_active_heartbeats([f'compute-{i:02d}' for i in range(9)])
        self._trigger_cliff(svcs)
        self.assertEqual(self.service.heartbeat_consecutive_cliff_cycles, 0)


class TestHeartbeatPort(unittest.TestCase):
    """Test get_heartbeat_port configuration."""

    def test_default_port(self):
        config = instanceha.ConfigManager()
        with patch.dict(os.environ, {}, clear=True):
            os.environ.pop('HEARTBEAT_PORT', None)
            port = config.get_heartbeat_port()
            self.assertEqual(port, instanceha.DEFAULT_HEARTBEAT_PORT)

    def test_env_var_override(self):
        config = instanceha.ConfigManager()
        with patch.dict(os.environ, {'HEARTBEAT_PORT': '9999'}):
            port = config.get_heartbeat_port()
            self.assertEqual(port, 9999)

    def test_invalid_env_var(self):
        config = instanceha.ConfigManager()
        with patch.dict(os.environ, {'HEARTBEAT_PORT': 'not_a_number'}):
            port = config.get_heartbeat_port()
            self.assertEqual(port, instanceha.DEFAULT_HEARTBEAT_PORT)

    def test_out_of_range_port(self):
        config = instanceha.ConfigManager()
        with patch.dict(os.environ, {'HEARTBEAT_PORT': '99999'}):
            port = config.get_heartbeat_port()
            self.assertEqual(port, instanceha.DEFAULT_HEARTBEAT_PORT)

    def test_zero_port(self):
        config = instanceha.ConfigManager()
        with patch.dict(os.environ, {'HEARTBEAT_PORT': '0'}):
            port = config.get_heartbeat_port()
            self.assertEqual(port, instanceha.DEFAULT_HEARTBEAT_PORT)


class TestHeartbeatLockConcurrency(unittest.TestCase):
    """Test heartbeat_lock protects shared state between threads."""

    def setUp(self):
        config = instanceha.ConfigManager()
        self.service = instanceha.InstanceHAService(config)

    def test_concurrent_timestamp_writes(self):
        errors = []

        def writer(thread_id):
            try:
                for i in range(50):
                    hostname = f'host-{thread_id}-{i}'
                    with self.service.heartbeat_lock:
                        self.service.heartbeat_hosts_timestamp[hostname] = time.monotonic()
            except Exception as e:
                errors.append(str(e))

        threads = [threading.Thread(target=writer, args=(t,)) for t in range(10)]
        for t in threads:
            t.start()
        for t in threads:
            t.join(timeout=5)

        self.assertEqual(errors, [])
        self.assertEqual(len(self.service.heartbeat_hosts_timestamp), 500)

    def test_concurrent_read_write(self):
        """Test concurrent reads and writes don't raise exceptions."""
        errors = []

        def writer():
            try:
                for i in range(100):
                    with self.service.heartbeat_lock:
                        self.service.heartbeat_hosts_timestamp[f'host-{i}'] = time.monotonic()
            except Exception as e:
                errors.append(f'writer: {e}')

        def reader():
            try:
                for _ in range(100):
                    with self.service.heartbeat_lock:
                        for k, v in list(self.service.heartbeat_hosts_timestamp.items()):
                            _ = v  # Read the value
            except Exception as e:
                errors.append(f'reader: {e}')

        threads = []
        for _ in range(5):
            threads.append(threading.Thread(target=writer))
            threads.append(threading.Thread(target=reader))

        for t in threads:
            t.start()
        for t in threads:
            t.join(timeout=10)

        self.assertEqual(errors, [])


class TestHeartbeatConfig(unittest.TestCase):
    """Test heartbeat configuration items."""

    def test_check_heartbeat_in_config_map(self):
        config = instanceha.ConfigManager()
        self.assertIn('CHECK_HEARTBEAT', config._config_map)

    def test_heartbeat_timeout_in_config_map(self):
        config = instanceha.ConfigManager()
        self.assertIn('HEARTBEAT_TIMEOUT', config._config_map)

    def test_heartbeat_timeout_default(self):
        config = instanceha.ConfigManager()
        self.assertEqual(config._config_map['HEARTBEAT_TIMEOUT'].default, 120)

    def test_heartbeat_timeout_range(self):
        config = instanceha.ConfigManager()
        item = config._config_map['HEARTBEAT_TIMEOUT']
        self.assertEqual(item.min_val, 30)
        self.assertEqual(item.max_val, 600)

    def test_check_heartbeat_default_false(self):
        config = instanceha.ConfigManager()
        self.assertEqual(config._config_map['CHECK_HEARTBEAT'].default, False)


if __name__ == '__main__':
    unittest.main()
