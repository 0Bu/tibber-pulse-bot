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
    "needs.test.outputs.image_changed == 'true'",
}
assert checks["permissions"] == {"contents": "read"}
assert checks["jobs"]["test"]["outputs"]["image_changed"] == "${{ steps.image.outputs.changed }}"
assert call["permissions"] == {"contents": "write", "actions": "write"}
print("Release workflow gate verified")
