"""Exercise the shipped Linux proof without credentials, a VM or an external network."""
import contextlib
import hashlib
import importlib.util
import io
import json
import os
import shutil
from pathlib import Path
import socket
import subprocess
import tempfile
import threading
import time
import unittest
from unittest.mock import patch

source = Path(__file__).resolve().parents[1] / "cmd/atelier/skill/mac-test-fleet.py"
spec = importlib.util.spec_from_file_location("proof", source)
proof = importlib.util.module_from_spec(spec)
spec.loader.exec_module(proof)

FACTS = dict(host_id="4362a220-5d8e-4b6a-9f0e-0c1d2e3f4a5b",
             instance_id="daabe9a9-6f1c-4c3e-9a51-2f0d7f1e8b42", api_revision=12)
STATUS = dict(FACTS, you={"admission": "peer_credentials"}, listeners=["private"], pid=123)
WHO = dict(StableID="guest", Tags=["tag:test"])


@contextlib.contextmanager
def workspace():
    with tempfile.TemporaryDirectory() as home, patch.dict(os.environ, HOME=home):
        previous = os.getcwd()
        os.chdir(home)
        try:
            yield Path(home)
        finally:
            os.chdir(previous)


class ProofTest(unittest.TestCase):
    def test_enrollment(self):
        for case in ("logout", "interrupt", "wrong-peer", "wrong-tag", "shared", "offline", "oversized",
                     "join-timeout", "before-join", "interrupted", "no-id", "no-record", "lost-record",
                     "exchange", "logout-failure", "cancel-failure", "observer-lost"):
            with self.subTest(case=case), workspace() as home:
                self.exercise(home, case)

    def exercise(self, home, case):
        pins = dict(host_id="mac", image="approved", permissions="preapproved",
                    approval="atelier", artifact={"build": "1"})
        path = home / "pins"
        path.write_text(json.dumps(pins))
        key = "tskey-auth-fixture"
        steps = []
        node = {"Tags": ["tag:other" if case == "wrong-tag" else "tag:test"], "ShareeNode": case == "shared"}
        observer = {"mac": {"Online": True}}
        record = home / "atelier-0000000000000000.json"
        if case == "no-record":
            record.write_text("preserve")
        if case == "lost-record":
            Path(str(record) + ".new").touch()

        def cli(args, *, input=None, **options):
            self.assertNotIn(key, str(args))
            if "server.status" in args:
                self.assertEqual(args, ("atelier", "--host", "@self", "--request-timeout", "3s",
                                        "api", "call", "server.status", "--json"))
                self.assertEqual(options["stdin"], proof.subprocess.DEVNULL)
                return json.dumps(STATUS)
            request = json.loads(input)
            if "job.get" in args:
                return json.dumps(dict(host_id="mac", job_id="job", result=dict(
                    network="offline" if case == "offline" else "standard",
                    image="approved", permissions="preapproved", approval="atelier", verified_artifact=pins["artifact"],
                    passed=["app_accessibility"], session=dict(ready=True, next_sequence=len(steps)+1))))
            if "job.cancel" in args:
                steps.append("interrupt")
                if case == "cancel-failure":
                    raise TimeoutError()
                return "{}"
            self.assertIn("mac_test.exec", args)
            cmd = request["argv"]
            self.assertNotIn(key, str(cmd))
            self.assertNotIn("./jq", cmd[2])
            self.assertEqual(request["sequence"], len(steps)+1)
            result = dict(outcome="exited", exit_code=0, output_discarded=request["discard_output"])
            if "ts up " in cmd[2]:
                steps.append("join")
                self.assertEqual(request["stdin"], key)
                self.assertTrue(request["discard_output"])
                self.assertIs(json.loads(record.read_text())["seen"], False)
                node["HostName"] = cmd[-1]
                if case in ("before-join", "interrupted"):
                    raise KeyboardInterrupt()
                if case == "join-timeout":
                    raise TimeoutError()
            elif "ts status" in cmd[2]:
                steps.append("identity")
                self.assertIn("/usr/bin/jq", cmd[2])
                result["stdout"] = "" if case in ("before-join", "no-id") else "guest"
            elif "ts whois" in cmd[2]:
                steps.append("peer")
                self.assertIn("/usr/bin/jq", cmd[2])
                result["stdout"] = "other" if case == "wrong-peer" else "linux"
            elif "ts logout" in cmd[2]:
                steps.append("logout")
                self.assertTrue(request["discard_output"])
                if case in ("logout-failure", "cancel-failure"):
                    result["exit_code"] = 1
            else:
                self.assertIn("--state=mem:", cmd[2])
                self.assertIn("for tool in tailscale tailscaled;", cmd[2])
                steps.append("install")
            return json.dumps(result)

        after = TimeoutError() if case == "observer-lost" else ("ip", observer)
        snapshots = [("ip", observer), ("ip", {"guest": node}), after]
        issue = key + ("x"*500 if case == "oversized" else "\n")
        with patch.object(proof.subprocess, "check_output", cli), \
             patch.object(proof, "inventory", side_effect=snapshots), \
             patch.object(proof.secrets, "token_hex", return_value="0"*16), \
             patch.object(proof, "exchange") as transfer, patch("sys.stdin", io.StringIO(issue)), \
             contextlib.redirect_stdout(io.StringIO()) as log:
            if case == "exchange":
                transfer.side_effect = TimeoutError()
            if case in ("logout", "interrupt"):
                proof.run("mac", "job", path, "linux", "tag:test", "12345", case)
                self.assertEqual(steps, ["install", "join", "identity", "peer", case])
                transfer.assert_called_once()
                self.assertEqual(transfer.call_args[0][-1], FACTS)
            else:
                with self.assertRaises((ValueError, OSError, KeyboardInterrupt)):
                    proof.run("mac", "job", path, "linux", "tag:test", "12345")
                if case in ("exchange", "logout-failure", "cancel-failure", "observer-lost"):
                    transfer.assert_called_once()
                else:
                    transfer.assert_not_called()
                if case in ("offline", "oversized", "no-record"):
                    self.assertNotIn("join", steps)
                elif case in ("logout-failure", "cancel-failure"):
                    self.assertEqual(steps[-2:], ["logout", "interrupt"])
                else:
                    self.assertEqual(steps[-1], "logout")
            self.assertNotIn(key, log.getvalue())
            if case == "no-record":
                self.assertEqual(record.read_text(), "preserve")
            if "join" in steps:
                self.assertEqual(steps.count("join"), 1)
                self.assertNotIn(key, record.read_text())
                saved = json.loads(record.read_text())
                if case in ("wrong-tag", "shared", "before-join", "no-id", "lost-record", "observer-lost"):
                    self.assertIn("Outstanding cleanup", log.getvalue())
                    self.assertNotIn("removed", log.getvalue())
                    if case != "observer-lost":
                        with self.assertRaises(ValueError):
                            proof.check(record)
                else:
                    self.assertIn("removed", log.getvalue())
                    self.assertIs(saved["seen"], True)
                if case not in ("before-join", "no-id", "lost-record"):
                    self.assertEqual(saved["guest"], "guest")

    def test_record_permissions(self):
        with workspace() as home:
            previous = os.umask(0o022)
            try:
                for initial in (True, False):
                    proof.save("proof.json", {"seen": not initial}, initial=initial)
                    self.assertEqual((home / "proof.json").stat().st_mode & 0o777, 0o600)
            finally:
                os.umask(previous)

    def test_invalid_port(self):
        for port in (" 1234", "01234", "12_34", "1023", "65536"):
            with self.subTest(port=port), self.assertRaises(ValueError):
                proof.run("mac", "job", "unused", "linux", "tag:test", port)

    def test_cleanup_outstanding(self):
        with patch.object(proof.time, "sleep"), patch.object(proof, "inventory") as status:
            for remaining in ({}, {"observer": {"Online": True}, "guest": {"Online": False}}):
                status.return_value = ("ip", remaining)
                with self.assertRaises(TimeoutError):
                    proof.removed("linux", "guest")
        status = dict(BackendState="Running", Self=dict(ID="linux", TailscaleIPs=["100.64.0.2"]), Peer=None)
        with patch.object(proof, "read_json", return_value=status):
            with self.assertRaises(ValueError):
                proof.inventory("linux")

    def test_status_admission(self):
        for invalid in (dict(you={"admission": "tailscale_owner"}), dict(host_id=""), dict(api_revision=True)):
            with patch.object(proof, "read_json", return_value=dict(STATUS, **invalid)):
                with self.assertRaises(ValueError):
                    proof.facts()


class Listener:
    """Give the real one-shot handler one anonymous socket, without binding."""
    def __init__(self, conn):
        self.conn = conn

    def settimeout(self, timeout):
        self.timeout = timeout

    def accept(self):
        return self.conn, ("ip", 12345)


class ExchangeTest(unittest.TestCase):
    def test_curl_upload(self):
        # Exercise curl's actual request target and framing on loopback.
        # With a trailing slash, -T sent would normally PUT /sent.
        def guest(script, ip, port, stdin, deadline):
            script = script.replace("--socks5-hostname 127.0.0.1:1055", "--noproxy '*'")
            if not shutil.which("shasum"):
                script = script.replace("shasum -a 256", "sha256sum")
            return subprocess.check_output(
                ["/bin/bash", "-euc", script, "proof", ip, port], input=stdin,
                text=True, timeout=5)

        with workspace(), socket.create_server(("127.0.0.1", 0)) as listener, \
             patch.object(proof.socket, "create_server", return_value=listener), \
             patch.object(proof, "read_json", side_effect=[{"Node": WHO}, STATUS]), \
             contextlib.redirect_stdout(io.StringIO()):
            ip, port = listener.getsockname()
            proof.exchange(guest, ip, str(port), "guest", "tag:test", "linux", FACTS)

    def test_challenge_and_round_trip(self):
        for case in ("ok", "wrong-id", "wrong-tag", "shared", "wrong-facts", "wrong-data", "malformed", "early"):
            with self.subTest(case=case), contextlib.ExitStack() as stack:
                request, response = (stack.enter_context(s) for s in socket.socketpair())
                request.settimeout(3)
                listener = contextlib.nullcontext(Listener(response))
                stack.enter_context(patch.object(proof.socket, "create_server", return_value=listener))
                who = dict(WHO)
                if case == "wrong-id":
                    who["StableID"] = "stranger"
                elif case == "wrong-tag":
                    who["Tags"] = ["tag:test", "tag:other"]
                elif case == "shared":
                    who["Sharer"] = 123
                reads = stack.enter_context(patch.object(proof, "read_json", side_effect=[{"Node": who}, STATUS]))
                stack.enter_context(contextlib.redirect_stdout(io.StringIO()))

                def exchange(script, ip, port, stdin, deadline):
                    self.assertIn("--http1.0 -H 'Expect:'", script)
                    self.assertLessEqual(deadline - time.monotonic(), 25)
                    if case == "early":
                        raise TimeoutError()
                    data = stdin.encode()
                    line = b"bad" if case == "malformed" else b"PUT / HTTP/1.0"
                    packet = line + b"\r\nContent-Length: 4096\r\n\r\n" + data
                    if case == "wrong-data":
                        packet = packet[:-1] + b"!"
                    try:
                        request.sendall(packet)
                        with request.makefile("rb") as f:
                            response_bytes = f.read()
                    except (BrokenPipeError, ConnectionResetError):
                        response_bytes = b""
                    if case not in ("ok", "wrong-facts"):
                        self.assertEqual(response_bytes, b"")
                        return ""
                    header, body = response_bytes.split(b"\r\n\r\n", 1)
                    self.assertEqual(header, b"HTTP/1.0 200 OK")
                    reply, returned = body.split(b"\n", 1)
                    self.assertEqual(json.loads(reply)["status"], FACTS)
                    self.assertEqual(returned, data)
                    digest = hashlib.sha256(data).hexdigest()
                    return f"{reply.decode()}\n{digest}  sent\n{digest}  returned"

                expected = dict(FACTS, api_revision=13) if case == "wrong-facts" else FACTS
                args = (exchange, "ip", 12345, "guest", "tag:test", "linux", expected)
                if case == "ok":
                    proof.exchange(*args)
                else:
                    with self.assertRaises((ValueError, TimeoutError)):
                        proof.exchange(*args)
                if case == "early":
                    self.assertLessEqual(reads.call_count, 1)
                else:
                    self.assertEqual(reads.call_count, 2 if case in ("ok", "wrong-facts") else 1)

    def test_absolute_deadline(self):
        with contextlib.ExitStack() as stack:
            request, response = (stack.enter_context(s) for s in socket.socketpair())
            stack.enter_context(patch.object(proof, "read_json", return_value={"Node": WHO}))
            stop = threading.Event()
            worker = threading.Thread(target=proof.serve, args=(
                Listener(response), stop, time.monotonic()+.15, "guest", "tag:test", "linux", "nonce", b"x"))
            worker.start()
            try:
                for _ in range(40):
                    try:
                        request.sendall(b"P")
                    except BrokenPipeError:
                        break
                    time.sleep(.02)
                worker.join(.1)
                self.assertFalse(worker.is_alive())
            finally:
                stop.set()
                worker.join(1)


if __name__ == "__main__":
    unittest.main()
