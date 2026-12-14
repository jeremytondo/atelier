"""Run the documented channel switch with real mise and a loopback GitHub API."""

import io
import json
import shutil
import subprocess
import tarfile
import tempfile
import threading
import tomllib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import unquote, urlsplit

TOOL = "github:jeremytondo/atelier"
ASSET = "atelier_linux_amd64.tar.gz"
STABLE = "core/v0.5.0"
DEV = "core/dev/v0.5.1-dev.2+1234567"
NEXT = "core/dev/v0.5.1-dev.10+abcdef0"


def archive(tag):
    data = f"#!/bin/sh\necho {tag}\n".encode()
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as tar:
        info = tarfile.TarInfo("atelier")
        info.size, info.mode = len(data), 0o755
        tar.addfile(info, io.BytesIO(data))
    return buf.getvalue()


class Releases(BaseHTTPRequestHandler):
    def do_GET(self):
        path = unquote(urlsplit(self.path).path)
        tags = self.server.tags
        routes = {}
        releases = []
        for index, tag in enumerate(tags, 1):
            download = f"/download/{tag}/{ASSET}"
            url = f"http://127.0.0.1:{self.server.server_port}{download}"
            routes[download] = archive(tag)
            release = dict(
                id=index, tag_name=tag, draft=False, prerelease="/dev" in tag,
                created_at="2025-01-01T00:00:00Z", published_at="2025-01-01T00:00:00Z",
                assets=[dict(id=index, name=ASSET, url=url, browser_download_url=url,
                             size=len(routes[download]), content_type="application/gzip")],
            )
            releases.append(release)
            routes[f"/repos/jeremytondo/atelier/releases/tags/{tag}"] = release
        routes["/repos/jeremytondo/atelier/releases/latest"] = releases[0]
        routes["/repos/jeremytondo/atelier/releases"] = releases[::-1]
        if path not in routes:
            self.send_error(404)
            return
        value = routes[path]
        binary = isinstance(value, bytes)
        body = value if binary else json.dumps(value).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/octet-stream" if binary else "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def check(home, server):
    mise = shutil.which("mise")
    env = dict(HOME=str(home), PATH="/usr/bin:/bin", MISE_USE_VERSIONS_HOST="0", MISE_YES="1")

    def run(*args):
        return subprocess.check_output([mise, *args], env=env, cwd=home, text=True, timeout=30).strip()

    def select(action, tag):
        if action == "upgrade":
            run("upgrade", "--global", "--", TOOL)
        else:
            run("install", TOOL)
        selected = run("exec", "--", "atelier")
        root = home / ".local/share/mise/installs/github-jeremytondo-atelier"
        assert selected == tag, (selected, tag)
        assert (root / "global/atelier").samefile(run("which", "atelier"))
        assert (root / "latest/atelier").samefile(root / "0.5.0/atelier")

    def fixture(config):
        options = tomllib.loads(config)["tools"][TOOL]
        options["api_url"] = f"http://127.0.0.1:{server.server_port}"
        return f'[tools."{TOOL}"]\n' + "".join(f"{k} = {json.dumps(v)}\n" for k, v in options.items())

    conf = home / ".config/mise"
    conf.mkdir(parents=True)
    (conf / "miserc.local.toml").write_text('env = ["workstation"]\n')
    (conf / "config.workstation.toml").write_text(fixture(
        '[tools]\n"github:jeremytondo/atelier" = { version = "latest", version_prefix = "core/v", minimum_release_age = "0s" }\n'
    ))
    select("install", STABLE)
    override = conf / "config.local.toml"
    guide = (Path(__file__).resolve().parents[1] / "docs/setup.md").read_text()
    example = guide.split("## Core release channels\n")[1].split("```toml\n")[1].split("```")[0]
    override.write_text(fixture(example))
    select("install", DEV)
    server.tags.append(NEXT)
    shutil.rmtree(home / ".cache/mise", ignore_errors=True)
    select("upgrade", NEXT)
    override.unlink()
    select("install", STABLE)


with tempfile.TemporaryDirectory() as tmp, ThreadingHTTPServer(("127.0.0.1", 0), Releases) as server:
    server.tags = [STABLE, "mac/dev", "os/v1.0.0", DEV]
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        check(Path(tmp), server)
    finally:
        server.shutdown()
