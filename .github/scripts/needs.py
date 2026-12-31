#!/usr/bin/env python3
"""The one check of a workflow that branch rules require. It fails unless every job of NEEDS has succeeded.

NEEDS     the needs context of the job, as JSON
MAY_SKIP  names of jobs, separated by spaces, that are skipped on purpose in this run
"""

import json
import os
import sys


def failed(needs, may_skip):
    return {name: job["result"] for name, job in needs.items()
            if job["result"] != "success" and not (job["result"] == "skipped" and name in may_skip)}


if __name__ == "__main__":
    needs = json.loads(os.environ["NEEDS"])
    for name, job in needs.items():
        print(f"{name}: {job['result']}")
    bad = failed(needs, os.environ.get("MAY_SKIP", "").split())
    for name, result in bad.items():
        print(f"::error::{name}: {result}")
    sys.exit(1 if bad or not needs else 0)
