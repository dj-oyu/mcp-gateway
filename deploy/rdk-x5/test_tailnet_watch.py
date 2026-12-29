import os
import unittest
from datetime import datetime, timedelta, timezone
from tempfile import TemporaryDirectory
from unittest.mock import patch
from tailnet_watch import check, main


class WatchTest(unittest.TestCase):
    def setUp(self):
        self.now = datetime.now(timezone.utc)
        self.peer = {"DNSName": "level-infinity-1.example.", "Online": False}
        self.status = {"BackendState": "Running", "Self": {}, "Peer": {"id": self.peer}}
        self.state = {}
        self.sent = []

    def run_check(self, seconds=0):
        check(self.status, self.now + timedelta(seconds=seconds), self.state,
              lambda label, msg: self.sent.append(label))

    def test_no_urgent_topic_skips_all_work(self):
        for env in ({}, {"GW_NTFY_TOPIC_URGENT": ""},
                    {"GW_NTFY_TOPIC_URGENT": "  ", "GW_NTFY_TOPIC_NORMAL": "normal"}):
            with self.subTest(env=env), patch.dict(os.environ, env, clear=True), \
                    patch("tailnet_watch.subprocess.check_output") as status, \
                    patch("tailnet_watch.notify") as notify:
                main()  # No state directory is needed either.
                status.assert_not_called()
                notify.assert_not_called()

    def test_configured_topic_runs_check(self):
        with TemporaryDirectory() as directory, \
                patch.dict(os.environ, STATE_DIRECTORY=directory, GW_NTFY_TOPIC_URGENT="urgent"), \
                patch("tailnet_watch.subprocess.check_output",
                      return_value=b'{"BackendState":"Running","Self":{}}') as status:
            main()
            status.assert_called_once()

    def test_power_off_and_disappearance(self):
        self.peer["KeyExpiry"] = (self.now + timedelta(days=20)).isoformat()
        self.run_check()
        self.status["Peer"] = None
        self.run_check(600)
        self.assertEqual(self.sent, [])

    def test_expiry_and_dedup(self):
        self.peer["KeyExpiry"] = (self.now + timedelta(days=14)).isoformat()
        for day in [0, 7, 13, 14]:
            self.run_check(day * 86400)
            self.run_check(day * 86400 + 300)
        self.assertEqual(self.sent, ["LEVEL-Infinity"] * 4)

    def test_auth(self):
        self.status["BackendState"] = "NeedsLogin"
        self.run_check()
        self.run_check(299)
        self.assertFalse(self.sent)
        self.run_check(300)
        self.run_check(600)
        self.assertEqual(self.sent, ["RDK X5"])
        self.status["BackendState"] = "Running"
        self.run_check(900)
        self.assertNotIn("auth", self.state)

    def test_retry(self):
        self.status["Self"]["KeyExpiry"] = self.now.isoformat()
        with self.assertRaises(OSError):
            check(self.status, self.now, self.state, lambda *_: self.fail_send())
        self.run_check(300)
        self.assertEqual(self.sent, ["RDK X5"])

    def fail_send(self):
        raise OSError()


if __name__ == "__main__":
    unittest.main()
