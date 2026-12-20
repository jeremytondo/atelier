"""Exercise the shipped Linux proof without credentials, a VM or a network."""
import contextlib
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import socket
import tempfile
import unittest
from unittest.mock import patch

source = Path(__file__).resolve().parents[1] / "cmd/atelier/skill/mac-test-fleet.py"
spec = importlib.util.spec_from_file_location("proof", source)
proof = importlib.util.module_from_spec(spec)
spec.loader.exec_module(proof)


class ProofTest(unittest.TestCase):
    def test_enrollment(self):
        for finish in ("logout", "interrupt", "wrong-peer", "wrong-tag", "offline"):
            with self.subTest(finish=finish), tempfile.TemporaryDirectory() as home:
                with patch.dict(os.environ, HOME=home), contextlib.chdir(home):
                    self.exercise(Path(home), finish)

    def exercise(self, home, finish):
        pins = dict(host_id="mac", image="approved", permissions="preapproved", approval="atelier", artifact={"build": "1"})
        path = home / "pins"
        path.write_text(json.dumps(pins))
        key = "tskey-auth-fixture"
        steps = []
        node = {"Tags": ["tag:other" if finish == "wrong-tag" else "tag:test"]}
        observer = {"mac": {"Online": True}}

        def cli(args, *, input, **options):
            self.assertNotIn(key, str(args))
            request = json.loads(input)
            if "job.get" in args:
                return json.dumps(dict(host_id="mac", job_id="job", result=dict(
                    network="offline" if finish == "offline" else "standard",
                    image="approved", permissions="preapproved", approval="atelier", verified_artifact=pins["artifact"],
                    passed=["app_accessibility"], session=dict(ready=True, next_sequence=len(steps)+1))))
            if "job.cancel" in args:
                steps.append("interrupt")
                return "{}"
            self.assertIn("mac_test.exec", args)
            cmd = request["argv"]
            self.assertNotIn(key, str(cmd))
            self.assertEqual(request["sequence"], len(steps)+1)
            result = dict(outcome="exited", exit_code=0, output_discarded=request["discard_output"])
            if "ts up " in cmd[2]:
                steps.append("join")
                self.assertEqual(request["stdin"], key)
                self.assertTrue(request["discard_output"])
                node["HostName"] = cmd[-1]
            elif "ts status" in cmd[2]:
                steps.append("identity")
                result["stdout"] = "guest"
            elif "ts whois" in cmd[2]:
                steps.append("peer")
                result["stdout"] = "other" if finish == "wrong-peer" else "linux"
            elif "ts logout" in cmd[2]:
                steps.append("logout")
            else:
                self.assertIn("--state=mem:", cmd[2])
                steps.append("install")
            return json.dumps(result)

        with patch.object(proof.subprocess, "check_output", cli), \
             patch.object(proof, "inventory", side_effect=[("ip", observer), ("ip", {"guest": node}), ("ip", observer)]), \
             patch.object(proof, "exchange") as transfer, patch("sys.stdin", io.StringIO(key)), \
             contextlib.redirect_stdout(io.StringIO()) as log:
            if finish in ("logout", "interrupt"):
                proof.run("mac", "job", path, "linux", "tag:test", "12345", finish)
                self.assertEqual(steps, ["install", "join", "identity", "peer", finish])
                transfer.assert_called_once()
                self.assertIn("removed", log.getvalue())
            else:
                with self.assertRaises(ValueError):
                    proof.run("mac", "job", path, "linux", "tag:test", "12345")
                transfer.assert_not_called()
                if finish == "offline":
                    self.assertEqual(steps, [])
                else:
                    self.assertEqual(steps[-1], "logout")
            self.assertNotIn(key, log.getvalue())

    def test_cleanup_outstanding(self):
        with patch.object(proof.time, "sleep"), patch.object(proof, "inventory") as status:
            for remaining in ({}, {"observer": {"Online": True}, "guest": {"Online": False}}):
                status.return_value = ("ip", remaining)
                with self.assertRaises(TimeoutError):
                    proof.removed("linux", "guest")

    def test_challenge_and_round_trip(self):
        # Run the real request handler on an anonymous socket pair.
        with contextlib.ExitStack() as stack:
            request, response = (stack.enter_context(s) for s in socket.socketpair())
            request.settimeout(3)
            response.settimeout(3)

            class Server:
                def __init__(self, address, handler):
                    self.handler = handler

                def __enter__(self):
                    return self

                def __exit__(self, *args):
                    pass

                def handle_request(self):
                    with response:
                        self.handler(response, ("ip", 12345), self)

            def exchange(script, ip, port, stdin):
                data = stdin.encode()
                request.sendall(b"PUT / HTTP/1.0\r\nContent-Length: 4096\r\n\r\n" + data)
                body = request.makefile("rb").read().split(b"\r\n\r\n", 1)[1]
                self.assertEqual(body[32:], data)
                digest = hashlib.sha256(data).hexdigest()
                return f"{body[:32].decode()}\n{digest}  sent\n{digest}  returned"

            who = {"Node": {"StableID": "guest", "Tags": ["tag:test"]}}
            with patch.object(proof.http.server, "HTTPServer", Server), patch.object(proof, "local", return_value=who):
                proof.exchange(exchange, "ip", 12345, "guest", "tag:test")


if __name__ == "__main__":
    unittest.main()
