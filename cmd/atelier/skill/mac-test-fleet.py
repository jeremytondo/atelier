#!/usr/bin/env python3
"""Linux coordinator and authorized test peer. See atelier skill show mac-test."""
import hashlib
import ipaddress
import json
import os
import re
import secrets
import signal
import socket
import subprocess
import sys
import threading
import time
import uuid


def require(condition):
    if not condition:
        raise ValueError()


def remaining(deadline, limit):
    if deadline is None:
        return limit
    budget = deadline - time.monotonic()
    if budget <= 0:
        raise TimeoutError()
    return min(budget, limit)


def read_json(*args, deadline=None):
    return json.loads(subprocess.check_output(
        args, stdin=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=remaining(deadline, 5)))


def inventory(peer, deadline=None):
    status = read_json("tailscale", "status", "--json", deadline=deadline)
    require(status["BackendState"] == "Running" and status["Self"]["ID"] == peer
            and isinstance(status["Peer"], dict))
    ip = next(ip for ip in status["Self"]["TailscaleIPs"]
              if ipaddress.ip_address(ip) in ipaddress.ip_network("100.64.0.0/10"))
    return ip, {node["ID"]: node for node in status["Peer"].values()}


def facts(deadline=None):
    # This is the entire read surface. Never forward a guest-supplied RPC,
    # the full status response, listener details or caller information.
    status = read_json("atelier", "--host", "@self", "--request-timeout", "3s",
                       "api", "call", "server.status", "--json", deadline=deadline)
    require(status["you"]["admission"] == "peer_credentials")
    for field in ("host_id", "instance_id"):
        require(str(uuid.UUID(status[field])) == status[field])
    require(type(status["api_revision"]) is int and status["api_revision"] > 0)
    return {k: status[k] for k in ("host_id", "instance_id", "api_revision")}


def save(path, record, initial=False):
    # Reserve the name before enrollment, then atomically advance each
    # checkpoint without losing the last good record on a failed write.
    target = path if initial else path + ".new"
    with os.fdopen(os.open(target, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600), "w") as f:
        json.dump(record, f)
        f.flush()
        os.fsync(f.fileno())
    if not initial:
        os.replace(target, path)
    directory = os.open(".", os.O_RDONLY)
    try:
        os.fsync(directory)
    finally:
        os.close(directory)


def check(record):
    with open(record) as f:
        observed = json.load(f)
    require(observed.get("seen") is True)
    removed(observed["peer"], observed["guest"])


def removed(peer, node):
    # Require a live independent observer. An offline flag is insufficient.
    require(peer != node and all(re.fullmatch(r"[A-Za-z0-9_-]+", v) for v in (peer, node)))
    deadline = time.monotonic() + 60
    for _ in range(30):
        _, peers = inventory(peer, deadline)
        if node not in peers and any(p.get("Online") is True for p in peers.values()):
            print("Guest stable ID removed from the Linux peer map", node)
            return
        time.sleep(remaining(deadline, 2))
    raise TimeoutError()


def serve(listener, stop, deadline, node, tag, peer, challenge, data):
    # One small HTTP/1.0 upload. No filesystem, diagnostics, redirects or
    # interim responses. Recheck the absolute deadline even on trickled bytes.
    def receive(sock, operation, *args):
        while not stop.is_set():
            sock.settimeout(remaining(deadline, .25))
            try:
                return operation(*args)
            except socket.timeout:
                pass
        raise TimeoutError()

    try:
        conn, addr = receive(listener, listener.accept)
        with conn:
            source = read_json("tailscale", "whois", "--json", addr[0], deadline=deadline)["Node"]
            require(source["StableID"] == node and source.get("Tags") == [tag]
                    and source.get("Sharer", 0) == 0)
            message = b""
            while True:
                chunk = receive(conn, conn.recv, 4096)
                require(chunk)
                message += chunk
                headers, sep, body = message.partition(b"\r\n\r\n")
                require(len(headers) <= 4096 and len(body) <= len(data))
                if sep and len(body) == len(data):
                    break
            lines = headers.split(b"\r\n")
            require(lines[0] == b"PUT / HTTP/1.0" and f"Content-Length: {len(data)}".encode() in lines
                    and body == data and not stop.is_set())
            reply = dict(challenge=challenge, peer=peer, status=facts(deadline))
            conn.settimeout(remaining(deadline, 5))
            if not stop.is_set():
                conn.sendall(b"HTTP/1.0 200 OK\r\n\r\n" + json.dumps(reply).encode() + b"\n" + body)
    except Exception:
        # Close silently. The caller requires a complete, matching response.
        return


def exchange(exec_guest, ip, port, node, tag, peer, expected):
    challenge = secrets.token_hex(16)
    data = secrets.token_hex(2048)
    digest = hashlib.sha256(data.encode()).hexdigest()
    deadline = time.monotonic() + 25
    stop = threading.Event()
    with socket.create_server((ip, int(port)), backlog=1) as listener:
        thread = threading.Thread(target=serve, daemon=True, args=(
            listener, stop, deadline, node, tag, peer, challenge, data.encode()))
        thread.start()
        try:
            result = exec_guest(r"""
cat > sent
/usr/bin/curl -qfsS --http1.0 -H 'Expect:' --max-time 20 --noproxy '' --socks5-hostname 127.0.0.1:1055 \
    --upload-file sent --request-target / "http://$1:$2/" > received
head -n 1 received
tail -n +2 received > returned
shasum -a 256 sent returned
""", ip, port, stdin=data, deadline=deadline)
            reply, sent, returned = result.splitlines()
            require(json.loads(reply) == dict(challenge=challenge, peer=peer, status=expected)
                    and sent == digest + "  sent" and returned == digest + "  returned")
            print("Linux Atelier server.status read", expected, "file round trip SHA-256", digest)
        finally:
            stop.set()
            thread.join(timeout=.5)


def run(host, job, pins, peer, tag, port, finish="logout"):
    require(finish in ("logout", "interrupt") and re.fullmatch(r"tag:[A-Za-z][A-Za-z0-9-]*", tag)
            and re.fullmatch(r"[A-Za-z0-9_-]+", peer)
            and re.fullmatch(r"[1-9][0-9]{3,4}", port) and 1024 <= int(port) <= 65535)
    with open(pins) as f:
        start = json.load(f)
    ip, before = inventory(peer)
    expected = facts()
    name = "atelier-" + secrets.token_hex(8)

    def call(method, deadline=None, **params):
        # Even malformed responses and CLI diagnostics stay out of logs.
        return json.loads(subprocess.check_output(
            ["atelier", "--host", host, "--request-timeout", "75s", "api",
             "call", method, "-", "--json"], input=json.dumps(params).encode(),
            stderr=subprocess.DEVNULL, timeout=remaining(deadline, 80)))

    def guest(script, *args, stdin="", private=False, deadline=None):
        snap = call("job.get", deadline, job_id=job)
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
        result = call("mac_test.exec", deadline, host_id=start["host_id"], session_id=job,
                      sequence=s["next_sequence"], argv=["/bin/bash", "-c", cmd,
                      "proof", *args], stdin=stdin, discard_output=private)
        require(result["outcome"] == "exited" and result["exit_code"] == 0
                and not result.get("stdout_truncated")
                and (not private or result.get("output_discarded")))
        return result.get("stdout", "").strip()

    guest(r"""
mkdir atelier-fleet
cd atelier-fleet
/usr/bin/jq --version
for tool in tailscale tailscaled; do
    /usr/bin/install -m 700 "/usr/local/share/atelier-test/$tool" .
done
./tailscaled --tun=userspace-networking --state=mem: --socket="$PWD/socket" \
  --socks5-server=127.0.0.1:1055 --no-logs-no-support </dev/null >/dev/null 2>&1 &
for i in {1..50}; do [ ! -S socket ] || exit 0; sleep .1; done
exit 1
""")
    prefix = 'cd atelier-fleet\nts() { ./tailscale --socket="$PWD/socket" "$@"; }\n'
    key = sys.stdin.read(513)
    require(len(key) <= 512 and re.fullmatch(r"tskey-auth-[A-Za-z0-9_-]+\n?", key))
    path = name + ".json"
    record = dict(job=job, peer=peer, name=name, tag=tag, seen=False)
    save(path, record, initial=True)
    print("Pending enrollment", job, name, "Linux peer", peer, "cleanup record", path, flush=True)

    def teardown():
        if finish == "interrupt":
            call("job.cancel", job_id=job)
            return
        try:
            guest(prefix + "ts logout", private=True)
        except (Exception, KeyboardInterrupt):
            print("Logout unconfirmed. Requesting cancellation", job, flush=True)
            call("job.cancel", job_id=job)
            raise

    try:
        try:
            guest(prefix + 'ts up --timeout=30s --auth-key=file:/dev/stdin --hostname="$1" --accept-dns=false',
                  name, stdin=key.rstrip(), private=True)
        finally:
            # A lost reply can still mean a successful join. Only read back.
            del key
            node = guest(prefix + """ts status --json | /usr/bin/jq -er 'select(.BackendState=="Running") | .Self.ID'""")
            require(re.fullmatch(r"[A-Za-z0-9_-]+", node) and node != peer and node not in before)
            record["guest"] = node
            print("Pending cleanup for guest stable ID", node, flush=True)
            save(path, record)
            for _ in range(10):
                current_ip, now = inventory(peer)
                if node in now:
                    break
                time.sleep(1)
            require(current_ip == ip and now[node]["Tags"] == [tag] and now[node]["HostName"] == name
                    and not now[node].get("ShareeNode"))
            record["seen"] = True
            save(path, record)
        remote = guest(prefix + """ts whois --json "$1" | /usr/bin/jq -er '.Node | select((.Sharer // 0)==0) | .StableID'""", ip)
        require(remote == peer)
        print("Verified both stable IDs", peer, node, flush=True)
        exchange(lambda script, *a, **kw: guest(prefix + script, *a, **kw), ip, port, node, tag, peer, expected)
    finally:
        try:
            teardown()
        finally:
            try:
                require(record["seen"])
                removed(peer, record["guest"])
            except (Exception, KeyboardInterrupt):
                print("Outstanding cleanup. Reconcile with issuer", job, name, record.get("guest", "ID unknown"),
                      "record", path, flush=True)
                raise


if __name__ == "__main__":
    os.umask(0o077)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    try:
        if sys.argv[1] == "check":
            check(*sys.argv[2:])
        else:
            run(*sys.argv[1:])
    except (Exception, KeyboardInterrupt):
        sys.exit("Proof incomplete. Check job.get and outstanding enrollment or cleanup by stable ID. Never replay.")
