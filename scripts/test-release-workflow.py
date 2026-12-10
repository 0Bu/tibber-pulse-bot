#!/usr/bin/env python3
"""Check that the only automatic tag path follows successful tests on a main push."""

from pathlib import Path

import yaml


def workflow(name):
    path = Path(__file__).resolve().parents[1] / ".github" / "workflows" / name
    # BaseLoader keeps the Actions event key "on" as a string.
    return yaml.load(path.read_text(), Loader=yaml.BaseLoader)


checks = workflow("test.yml")
release = workflow("release.yml")
assert set(release["on"]) == {"workflow_call"}
call = checks["jobs"]["release"]
assert call["uses"] == "./.github/workflows/release.yml"
assert {"test", "helm"} <= set(call["needs"])
# A plain conjunction retains GitHub's implicit success() guard for all needs.
assert set(call["if"].split(" && ")) == {
    "github.event_name == 'push'",
    "github.ref == 'refs/heads/main'",
}
assert checks["permissions"] == {"contents": "read"}
assert call["permissions"] == {"contents": "write", "actions": "write"}
assert release["concurrency"] == {"group": "release", "queue": "max"}
tag_steps = release["jobs"]["tag"]["steps"]
assert tag_steps[0]["with"]["fetch-depth"] == "0"
assert 'scripts/release-tag.sh "$GITHUB_SHA"' in next(s["run"] for s in tag_steps if s.get("id") == "tag")
dispatch = next(s for s in tag_steps if "github-script@" in s.get("uses", ""))
assert dispatch["if"] == "steps.tag.outputs.tag != ''"
assert "expected_commit: context.sha" in dispatch["with"]["script"]
print("Release workflow gate verified")
