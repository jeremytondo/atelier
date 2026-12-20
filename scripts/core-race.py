"""Run the Core race suite in CI and report package and slow test timings."""

import json
import subprocess
from concurrent.futures import ThreadPoolExecutor


def race(args):
    result = subprocess.run(
        ["go", "test", "-race", "-count=1", "-json", *args], stdout=subprocess.PIPE,
    )
    for line in result.stdout.splitlines():
        event = json.loads(line)
        if result.returncode:
            print(event.get("Output", ""), end="")
        elif event["Action"] == "pass":
            test = event.get("Test", "")
            if not test or event["Elapsed"] >= 1:
                print(f'{event["Elapsed"]:7.2f}s  {event["Package"]} {test}')
    return result.returncode


# Session fixtures set process-wide environment variables. Split the longest
# test from the rest of its package in separate processes. Both halves use the
# same expression so a new or renamed test always runs in exactly one of them.
packages = subprocess.check_output(["go", "list", "./..."], text=True).splitlines()
sessions = "github.com/jeremytondo/atelier/internal/mactest"
packages.remove(sessions)
pattern = "^TestAppSession$"
with ThreadPoolExecutor(max_workers=3) as pool:
    results = list(pool.map(race, [["-run", pattern, sessions], ["-skip", pattern, sessions], packages]))
raise SystemExit(any(results))
