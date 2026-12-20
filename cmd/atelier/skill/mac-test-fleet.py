#!/usr/bin/env python3
"""Linux coordinator and authorized test peer. See atelier skill show mac-test."""
import hashlib
import http.server
import ipaddress
import json
import os
import re
import secrets
import subprocess
import sys
import threading
import time


def require(condition):
    if not condition:
        raise ValueError()


def local(*args):
    return json.loads(subprocess.check_output(
        ["tailscale", *args], stderr=subprocess.DEVNULL, timeout=5))


def inventory(peer):
    status = local("status", "--json")
    require(status["BackendState"] == "Running" and status["Self"]["ID"] == peer)
    ip = next(ip for ip in status["Self"]["TailscaleIPs"]
              if ipaddress.ip_address(ip) in ipaddress.ip_network("100.64.0.0/10"))
    return ip, {node["ID"]: node for node in status["Peer"].values()}


def check(record):
    with open(record) as f:
        observed = json.load(f)
    removed(observed["peer"], observed["guest"])


def removed(peer, node):
    # Require a live independent observer. An offline flag is insufficient.
    for _ in range(30):
        _, peers = inventory(peer)
        if node not in peers and any(p.get("Online") for p in peers.values()):
            print("Guest stable ID removed from the Linux peer map", node)
            return
        time.sleep(2)
    raise TimeoutError()


def exchange(exec_guest, ip, port, node, tag):
    # Serve only a fresh challenge and one bounded synthetic echo. No files,
    # arbitrary paths, HTTP diagnostics or access logs on the Linux machine.
    challenge = secrets.token_hex(16)
    data = secrets.token_hex(2048)
    digest = hashlib.sha256(data.encode()).hexdigest()

    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_PUT(self):
            if self.path != "/" or self.headers.get("Content-Length") != str(len(data)):
                return
            source = local("whois", "--json", self.client_address[0])["Node"]
            if source["StableID"] != node or source.get("Tags") != [tag]:
                return
            body = self.rfile.read(len(data))
            if hashlib.sha256(body).hexdigest() != digest:
                return
            self.send_response(200)
            self.end_headers()
            self.wfile.write(challenge.encode() + body)

    class Listener(http.server.HTTPServer):
        def handle_error(self, *args):
            pass

        def get_request(self):
            conn, addr = super().get_request()
            conn.settimeout(5)
            return conn, addr

    with Listener((ip, int(port)), Handler) as server:
        server.timeout = 25
        thread = threading.Thread(target=server.handle_request)
        thread.start()
        try:
            result = exec_guest(r"""
cat > sent
/usr/bin/curl -qfsS --max-time 20 --noproxy '' --socks5-hostname 127.0.0.1:1055 \
    --upload-file sent "http://$1:$2/" > received
head -c 32 received
echo
tail -c +33 received > returned
shasum -a 256 sent returned
""", ip, port, stdin=data)
            require(result.splitlines() == [
                challenge, digest + "  sent", digest + "  returned"])
            print("Linux challenge read and file round trip SHA-256", digest)
        finally:
            thread.join()


def run(host, job, pins, peer, tag, port, finish="logout"):
    require(finish in ("logout", "interrupt") and tag.startswith("tag:") and 1024 <= int(port) <= 65535)
    with open(pins) as f:
        start = json.load(f)
    ip, before = inventory(peer)
    name = "atelier-" + secrets.token_hex(8)
    print("Pending enrollment", job, name, "Linux peer", peer, flush=True)

    def call(method, **params):
        # Even malformed responses and CLI diagnostics stay out of logs.
        return json.loads(subprocess.check_output(
            ["atelier", "--host", host, "--request-timeout", "75s", "api",
             "call", method, "-", "--json"], input=json.dumps(params).encode(),
            stderr=subprocess.DEVNULL, timeout=80))

    def guest(script, *args, stdin="", private=False):
        snap = call("job.get", job_id=job)
        r = snap["result"]
        s = r["session"]
        require(start["permissions"] == "preapproved" and start.get("network", "standard") == "standard"
                and start["approval"] and r["approval"] == start["approval"]
                and snap["job_id"] == job and snap["host_id"] == start["host_id"]
                and s["ready"] and r["network"] == "standard"
                and r["image"] == start["image"] and r["permissions"] == "preapproved"
                and r["verified_artifact"] == start["artifact"]
                and "app_accessibility" in r["passed"])
        cmd = 'set -euo pipefail\numask 077\ncd /private/tmp\n' + script
        result = call("mac_test.exec", host_id=start["host_id"], session_id=job,
                      sequence=s["next_sequence"], argv=["/bin/bash", "-c", cmd,
                      "proof", *args], stdin=stdin, discard_output=private)
        require(result["outcome"] == "exited" and result["exit_code"] == 0
                and not result.get("stdout_truncated")
                and (not private or result.get("output_discarded")))
        return result.get("stdout", "").strip()

    guest(r"""
mkdir atelier-fleet
cd atelier-fleet
for tool in tailscale tailscaled jq; do
    /usr/bin/install -m 700 "/usr/local/share/atelier-test/$tool" .
done
./tailscaled --tun=userspace-networking --state=mem: --socket="$PWD/socket" \
  --socks5-server=127.0.0.1:1055 --no-logs-no-support </dev/null >/dev/null 2>&1 &
for i in {1..50}; do [ ! -S socket ] || exit 0; sleep .1; done
exit 1
""")
    prefix = 'cd atelier-fleet\nts() { ./tailscale --socket="$PWD/socket" "$@"; }\n'
    key = sys.stdin.readline(512).strip()
    require(re.fullmatch(r"tskey-auth-[A-Za-z0-9_-]+", key))
    guest(prefix + 'ts up --timeout=30s --auth-key=file:/dev/stdin --hostname="$1" --accept-dns=false',
          name, stdin=key, private=True)
    del key
    try:
        node = guest(prefix + """ts status --json | ./jq -er 'select(.BackendState=="Running") | .Self.ID'""")
        require(re.fullmatch(r"[A-Za-z0-9_-]+", node) and node != peer and node not in before)
        print("Pending cleanup for guest stable ID", node, flush=True)
        remote = guest(prefix + """ts whois --json "$1" | ./jq -er '.Node.StableID'""", ip)
        require(remote == peer)
        # A newly authorized node can take a moment to reach the peer map.
        for _ in range(10):
            _, now = inventory(peer)
            if node in now:
                break
            time.sleep(1)
        require(now[node]["Tags"] == [tag] and now[node]["HostName"] == name)
        record = name + ".json"
        with open(record, "x") as f:
            json.dump(dict(peer=peer, guest=node, job=job), f)
            f.flush()
            os.fsync(f.fileno())
        print("Verified both stable IDs", peer, node, "cleanup record", record, flush=True)
        exchange(lambda script, *a, **kw: guest(prefix + script, *a, **kw), ip, port, node, tag)
    finally:
        if finish == "logout":
            guest(prefix + "ts logout", private=True)
        else:
            call("job.cancel", job_id=job)
    check(record)


if __name__ == "__main__":
    os.umask(0o077)
    try:
        if sys.argv[1] == "check":
            check(*sys.argv[2:])
        else:
            run(*sys.argv[1:])
    except (Exception, KeyboardInterrupt):
        sys.exit("Proof incomplete. Check job.get and outstanding enrollment or cleanup by stable ID. Never replay.")
