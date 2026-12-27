"""Run the Core race suite in CI and report package and slow test timings."""

import json
import subprocess


def race(args):
    return subprocess.run(
        ["go", "test", "-race", "-count=1", "-json", *args],
        capture_output=True, text=True, errors="replace",
    )


def report(result):
    print(result.stderr, end="")
    events = []
    malformed = False
    for line in result.stdout.splitlines():
        try:
            events.append(json.loads(line))
        except json.JSONDecodeError:
            print(line)
            malformed = True

    # A race or panic can be reported outside the test that failed.
    failed = {e["Package"] for e in events if e["Action"] == "fail"}
    for event in events:
        action = event["Action"]
        if action == "build-output":
            print(event["Output"], end="")
        elif action == "output" and event["Package"] in failed:
            output = event["Output"]
            if not output.lstrip().startswith(("=== ", "--- PASS: ")):
                print(output, end="")
        elif action in ("pass", "fail"):
            test = event.get("Test", "")
            elapsed = event.get("Elapsed", 0)
            if not test or elapsed >= 1 or action == "fail":
                print(f'{elapsed:7.2f}s  {action}  {event["Package"]} {test}')
    return result.returncode or malformed


raise SystemExit(report(race(["./..."])))
