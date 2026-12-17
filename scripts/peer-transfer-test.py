"""Exercise a planned SQLite move and independent recovery on loopback (ATE-185)."""

import hashlib
import os
import shutil
import sqlite3
import tempfile
import threading
from contextlib import closing, contextmanager
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from time import perf_counter


class Snapshot(BaseHTTPRequestHandler):
    timeout = 5

    def do_GET(self):
        if self.path != "/snapshot":
            self.send_error(404)
            return
        data = self.server.data
        self.send_response(200)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data[:len(data) // 2] if self.server.interrupt else data)

    def log_message(self, *args):
        pass


def database(path):
    # A stopped service or a partial copy must never create a fresh database.
    return closing(sqlite3.connect(path.as_uri() + "?mode=rw", uri=True))


def write(path, name):
    with database(path) as db:
        db.execute("INSERT INTO events VALUES (?, randomblob(262144))", (name,))
        db.commit()


def check_inactive(path):
    try:
        write(path, "unexpected")
    except sqlite3.OperationalError:
        assert not path.exists()
        return
    raise AssertionError(f"unexpected writer at {path}")


def events(path, *, standalone=False):
    # Only a completed snapshot can safely ignore SQLite journals.
    options = "?mode=ro&immutable=1" if standalone else "?mode=ro"
    with closing(sqlite3.connect(path.as_uri() + options, uri=True)) as db:
        assert db.execute("PRAGMA integrity_check").fetchall() == [("ok",)]
        return [row[0] for row in db.execute("SELECT name FROM events ORDER BY rowid")]


@contextmanager
def snapshot_of(source):
    # Keep the database and its journals together. Export committed state only.
    with tempfile.NamedTemporaryFile(dir=source.parent.parent, suffix=".db") as snapshot:
        with database(source) as reader, closing(sqlite3.connect(snapshot.name)) as copy:
            reader.backup(copy)
        yield Path(snapshot.name)


def promote(part, target):
    # Old WAL or journal files could change a verified database on first open.
    if any(entry != part for entry in target.parent.iterdir()):
        raise FileExistsError("destination must contain only the staged snapshot")
    with part.open("rb") as file:
        os.fsync(file.fileno())
    part.replace(target)
    directory = os.open(target.parent, os.O_RDONLY)
    try:
        os.fsync(directory)
    finally:
        os.close(directory)


def transfer(snapshot, target, expected, interrupt=False):
    part = target.with_suffix(".part")
    data = snapshot.read_bytes()
    digest = hashlib.sha256(data).hexdigest()
    with HTTPServer(("127.0.0.1", 0), Snapshot) as server:
        server.data = data
        server.interrupt = interrupt
        server.timeout = 5
        worker = threading.Thread(target=server.handle_request)
        worker.start()
        try:
            start = perf_counter()
            with closing(HTTPConnection(*server.server_address, timeout=5)) as client:
                client.request("GET", "/snapshot")
                with client.getresponse() as response, part.open("wb") as out:
                    assert response.status == 200
                    shutil.copyfileobj(response, out)
            elapsed = perf_counter() - start
        finally:
            worker.join()

    received = part.read_bytes()
    print(f"{snapshot.parent.name} -> {target.parent.name}  "
          f"{len(received)}/{len(data)} bytes in {elapsed * 1000:.2f} ms")
    if interrupt:
        assert len(received) == len(data) // 2
    if hashlib.sha256(received).hexdigest() != digest:
        raise ValueError("snapshot checksum mismatch")
    assert events(part, standalone=True) == expected
    print(f"verified SHA-256 {digest} and SQLite contents")
    promote(part, target)


def move(source, target, interrupt=False):
    # All app connections are closed. Fence the entire state directory.
    stopped = source.parent.with_name("stopped")
    source.parent.rename(stopped)
    try:
        check_inactive(source)
        db = stopped / source.name
        with snapshot_of(db) as snapshot:
            transfer(snapshot, target, events(db), interrupt)
    except Exception:
        # A failure after rename (e.g. directory sync) must not start two writers.
        if not target.exists():
            stopped.rename(source.parent)
        raise


def check(root):
    source = root / "workstation" / "active" / "live.db"
    target = root / "Z4" / "live.db"
    backup = root / "backup" / "saved.db"
    for path in (source, target, backup):
        path.parent.mkdir(parents=True)
    with closing(sqlite3.connect(source)) as db:
        assert db.execute("PRAGMA journal_mode=WAL").fetchone() == ("wal",)
        db.execute("CREATE TABLE events (name TEXT UNIQUE, data BLOB)")
    write(source, "initial")

    # Take an online backup while another connection has an uncommitted write.
    with database(source) as writer:
        writer.execute("INSERT INTO events VALUES ('during-backup', NULL)")
        with snapshot_of(source) as snapshot:
            saved_digest = hashlib.sha256(snapshot.read_bytes()).digest()
            transfer(snapshot, backup, ["initial"])
        writer.commit()

    start = perf_counter()
    try:
        move(source, target, interrupt=True)
    except ValueError as error:
        assert str(error) == "snapshot checksum mismatch"
    else:
        raise AssertionError("accepted a truncated transfer")
    check_inactive(target)
    write(source, "after-interruption")
    print(f"interrupted, source resumed in {(perf_counter() - start) * 1000:.2f} ms")

    start = perf_counter()
    move(source, target)
    write(target, "on-Z4")
    downtime = perf_counter() - start
    check_inactive(source)
    committed = events(target)
    assert committed == ["initial", "during-backup", "after-interruption", "on-Z4"]
    print(f"move downtime {downtime * 1000:.2f} ms, 0 lost writes")

    shutil.rmtree(root / "workstation")
    start = perf_counter()
    shutil.rmtree(target.parent)
    target.parent.mkdir()
    assert hashlib.sha256(backup.read_bytes()).digest() == saved_digest
    transfer(backup, target, ["initial"])
    restored = events(target)
    write(target, "after-restore")
    downtime = perf_counter() - start
    assert events(target) == ["initial", "after-restore"]
    assert events(backup, standalone=True) == ["initial"]
    lost = [name for name in committed if name not in restored]
    assert lost == ["during-backup", "after-interruption", "on-Z4"]
    print(f"recovery downtime {downtime * 1000:.2f} ms, {len(lost)} lost writes {lost}")


if __name__ == "__main__":
    if not __debug__:
        raise SystemExit("Run without -O to enable checks")
    with tempfile.TemporaryDirectory() as home:
        os.environ["HOME"] = home
        check(Path(home))
