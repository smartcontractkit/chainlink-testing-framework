#!/usr/bin/env python3
"""Healthy only when the READY init stage has completed and no init script failed."""
import json
import sys
import urllib.request

port = 4566

try:
    with urllib.request.urlopen(f"http://localhost:{port}/_localstack/init/ready", timeout=2) as resp:
        data = json.load(resp)
except Exception as e:
    print(f"init endpoint not reachable: {e}")
    sys.exit(1)

failed = [s["name"] for s in data.get("scripts", []) if s.get("state") == "ERROR"]
if failed:
    print(f"init scripts failed: {', '.join(failed)}")
    sys.exit(1)

sys.exit(0 if data.get("completed") else 1)