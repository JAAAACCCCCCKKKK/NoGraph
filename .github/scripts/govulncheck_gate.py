#!/usr/bin/env python3
"""Turn govulncheck JSON into a merge gate that only blocks on actionable findings.

govulncheck exits non-zero for *any* vulnerability it can reach, which makes a
poor required check: a freshly disclosed stdlib CVE with no patch release yet
would block every unrelated pull request, and no PR author could do anything
about it.

This gate splits reachable findings in two:

  * a fix exists (``fixed_version`` is set) -> actionable, fail the job.
    The author bumps the Go toolchain or the offending dependency.
  * no fix published yet -> report as a warning and pass.

The scheduled run re-evaluates the warnings, so an unfixed vulnerability turns
into a hard failure on its own as soon as a patched version ships.

Reads govulncheck's ``-format json`` output on stdin. Exits 1 if any reachable
vulnerability has a fix available, otherwise 0.
"""

import json
import os
import sys

# govulncheck reports findings at several scan levels (module, package, then
# symbol). Only a symbol-level trace means our code actually reaches the
# vulnerable function; the coarser ones are just "this module is in the graph".
def is_reachable(finding):
    trace = finding.get("trace") or []
    return bool(trace and trace[0].get("function"))


def parse_stream(text):
    """govulncheck emits concatenated JSON objects, not a JSON array."""
    decoder = json.JSONDecoder()
    index, length = 0, len(text)
    while index < length:
        while index < length and text[index].isspace():
            index += 1
        if index >= length:
            break
        obj, index = decoder.raw_decode(text, index)
        yield obj


def annotate(level, message):
    """Emit a GitHub Actions annotation when running in CI, plain text locally."""
    if os.environ.get("GITHUB_ACTIONS") == "true":
        print("::{}::{}".format(level, message))
    else:
        print("{}: {}".format(level.upper(), message))


def describe(finding):
    modules = sorted({t.get("module", "?") for t in finding.get("trace") or []})
    return ", ".join(modules) or "?"


def main():
    text = sys.stdin.read()
    if not text.strip():
        print("govulncheck produced no output")
        return 1

    osv_summaries = {}
    findings = []
    for obj in parse_stream(text):
        if "osv" in obj and isinstance(obj["osv"], dict):
            entry = obj["osv"]
            osv_summaries[entry.get("id")] = entry.get("summary") or ""
        elif "finding" in obj:
            findings.append(obj["finding"])

    # Keep one record per vulnerability; prefer the reachable one.
    reachable = {}
    for finding in findings:
        if is_reachable(finding):
            reachable.setdefault(finding.get("osv"), finding)

    blocking = {k: v for k, v in reachable.items() if v.get("fixed_version")}
    unfixed = {k: v for k, v in reachable.items() if not v.get("fixed_version")}

    print(
        "reachable vulnerabilities: {} ({} with a fix available, "
        "{} awaiting a patch)".format(len(reachable), len(blocking), len(unfixed))
    )

    for osv_id, finding in sorted(unfixed.items()):
        annotate(
            "warning",
            "{} has no fix available yet ({}): {} "
            "-- not blocking; the scheduled scan will re-check.".format(
                osv_id, describe(finding), osv_summaries.get(osv_id, "")
            ),
        )

    for osv_id, finding in sorted(blocking.items()):
        annotate(
            "error",
            "{} is fixed in {} ({}): {} -- upgrade to clear this.".format(
                osv_id,
                finding["fixed_version"],
                describe(finding),
                osv_summaries.get(osv_id, ""),
            ),
        )

    if blocking:
        print(
            "\nFailing: {} reachable vulnerability(ies) have a published fix. "
            "Bump the Go toolchain or the affected dependency.".format(len(blocking))
        )
        return 1

    print("\nNo actionable vulnerabilities.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
