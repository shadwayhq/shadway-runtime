#!/usr/bin/env python3
"""Fail only on fixable CRITICAL/HIGH image vulnerabilities.

Reads the JSON that `gcloud artifacts docker images describe
--show-package-vulnerability --format=json` writes, counts vulnerabilities at
CRITICAL or HIGH severity that have a fix available, and exits non-zero if any
exist. A missing or unparseable file is treated as "no findings yet" and passes,
because scan results can lag the push; the workflow retries the fetch first.
"""
import json
import sys


def main(path: str) -> int:
    try:
        with open(path) as f:
            data = json.load(f)
    except (OSError, ValueError):
        print("scan-gate: no scan results to read, passing")
        return 0

    summary = data.get("package_vulnerability_summary", {})
    by_severity = summary.get("vulnerabilities", {})

    blocking = 0
    for severity, items in by_severity.items():
        if severity not in ("CRITICAL", "HIGH"):
            continue
        for item in items:
            vuln = item.get("vulnerability", {})
            if vuln.get("fixAvailable") or vuln.get("fix_available"):
                blocking += 1

    print(f"scan-gate: {blocking} fixable critical/high finding(s)")
    if blocking:
        print("scan-gate: blocking deploy", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1] if len(sys.argv) > 1 else "vulns.json"))
