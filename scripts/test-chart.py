#!/usr/bin/env python3
"""Check Kubernetes field types and rolling credentials in rendered Helm manifests."""

import subprocess

import yaml


def render(release="on", namespace="default", **values):
    cmd = ["helm", "template", release, "chart", "--namespace", namespace]
    for key, value in {"pulse.host": "bridge", "mqtt.host": "broker", **values}.items():
        if value is None:
            cmd.extend(["--set", f"{key}=null"])
        else:
            cmd.extend(["--set-string", f"{key}={value}"])
    result = subprocess.run(cmd, check=True, capture_output=True, text=True)
    return {doc["kind"]: doc for doc in yaml.safe_load_all(result.stdout)}


def container(docs):
    return docs["Deployment"]["spec"]["template"]["spec"]["containers"][0]


def check_managed(docs, data, name="on"):
    password, marker = [env["valueFrom"]["secretKeyRef"] for env in container(docs)["env"]]
    assert password == {"name": name, "key": "TIBBER_PULSE_PASSWORD"}
    assert marker["name"] == password["name"] and data[marker["key"]] == "ready"
    assert marker["key"] != password["key"]
    return marker["key"]


def client_id(docs):
    return next(arg for arg in container(docs)["args"] if arg.startswith("--mqtt-client-id="))


def main():
    inline = {"pulse.password": "fixture"}
    first = render(**inline)
    marker = check_managed(first, first["Secret"]["stringData"])
    rotated = render(**{"pulse.password": "new-fixture", "pulse.passwordRevision": "2"})
    assert check_managed(rotated, rotated["Secret"]["stringData"]) != marker
    # A publicly visible marker must never be a verifier for the inline password.
    same_revision = render(**{"pulse.password": "different-fixture"})
    assert check_managed(same_revision, same_revision["Secret"]["stringData"]) == marker

    without_sealed = {"pulse.sealedSecret": None}
    assert render(**inline, **without_sealed) == first
    existing = {"pulse.existingSecret": "external"}
    assert render(**existing, **without_sealed) == render(**existing)
    try:
        render(**without_sealed)
    except subprocess.CalledProcessError as err:
        assert "exactly one" in err.stderr
    else:
        raise AssertionError("no password source configured")

    sealed_markers = []
    for ciphertext in ["ciphertext-a", "ciphertext-b"]:
        docs = render(**{"pulse.sealedSecret.encryptedPassword": ciphertext})
        spec = docs["SealedSecret"]["spec"]
        assert spec["encryptedData"] == {"TIBBER_PULSE_PASSWORD": ciphertext}
        sealed_markers.append(check_managed(docs, spec["template"]["data"]))
    assert len(set(sealed_markers)) == 2

    # Strict sealing uses the rendered Secret name, including Helm's truncation.
    for override, name in [
        ("", "meter"),
        ("meter-east", "meter-east"),
        ("meter.east-1", "meter.east-1"),
        ("m" * 62 + "-east", "m" * 62),
        ("a." + "x" * 59 + "--z", "a." + "x" * 59),
        ("a." + "x" * 60 + ".z", "a." + "x" * 60),
        ("x" * 60 + ".--east", "x" * 60),
    ]:
        docs = render(release="meter", namespace="energy", fullnameOverride=override,
                      **{"pulse.sealedSecret.encryptedPassword": "ciphertext"})
        assert docs["Deployment"]["metadata"]["name"] == name
        sealed = docs["SealedSecret"]
        assert sealed["metadata"]["name"] == name
        assert sealed["spec"]["template"]["metadata"]["name"] == name
        check_managed(docs, sealed["spec"]["template"]["data"], name=name)

    docs = render(**{"pulse.existingSecret": "off", "pulse.passwordRevision": "2",
                     "mqtt.topic": "home: meter", "mqtt.clientID": "override"})
    dep = docs["Deployment"]
    assert dep["metadata"]["name"] == "on"
    assert dep["spec"]["selector"]["matchLabels"]["app.kubernetes.io/instance"] == "on"
    args = container(docs)["args"]
    assert all(isinstance(arg, str) for arg in args) and "--mqtt-topic=home: meter" in args
    assert client_id(docs) == "--mqtt-client-id=override"
    password, revision = container(docs)["env"]
    assert password["valueFrom"]["secretKeyRef"] == {"name": "off", "key": "TIBBER_PULSE_PASSWORD"}
    assert revision["value"] == "2"

    assert len({client_id(first), client_id(render(release="meter2", **inline)),
                client_id(render(namespace="other", **inline))}) == 3
    assert render(**inline, replicaCount="0")["Deployment"]["spec"]["replicas"] == 0
    try:
        render(**inline, replicaCount="2")
    except subprocess.CalledProcessError as err:
        assert "replicaCount must be 0 or 1" in err.stderr
    else:
        raise AssertionError("two concurrent publishers accepted")


if __name__ == "__main__":
    main()
    print("Chart regression checks passed")
