#!/usr/bin/env python3

# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Check CRI discovery and the rendered Fluent Bit policy with synthetic records."""

import fnmatch
import json
import os
import re
import subprocess
import sys
import tempfile
from collections import Counter
from pathlib import Path


def run_filters(data, image, records, metadata):
    # Replace live Kubernetes enrichment and the remote receiver. Keep the
    # real tail input settings, source filters, tag rewrite and Forward
    # serialization.
    sections = re.split(r"(?m)(?=^\[)", data["fluent-bit.conf"])
    tail = next(
        s
        for s in sections
        if s.startswith("[INPUT]") and re.search(r"(?m)^\s*Name\s+tail$", s)
    )
    # Point the chart's tail input at the CRI fixture. The container is
    # read-only, so leave out the offset database.
    tail = re.sub(r"(?m)^[ \t]*DB(\.\S+)?[ \t].*\n", "", tail)
    tail = re.sub(r"(?m)^([ \t]*Tag[ \t]+).+$", r"\g<1>kube.cri", tail)
    tail = re.sub(r"(?m)^([ \t]*Path[ \t]+).+$", r"\g<1>/test/cri.log", tail)
    filters = [
        s
        for s in sections
        if s.startswith("[FILTER]") and not re.search(r"(?m)^\s*Name\s+kubernetes$", s)
    ]
    forward = next(s for s in sections if s.startswith("[OUTPUT]"))
    match = re.search(r"(?m)^\s*Match\s+(\S+)$", forward)[1]
    port = re.search(r"(?m)^\s*Port\s+(\d+)$", forward)[1]
    forward = re.sub(r"(?m)^(\s*Host\s+)\S+$", r"\g<1>127.0.0.1", forward)
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        (root / "geneva-messages.lua").write_text(data["geneva-messages.lua"])
        # Also exercise CRI assembly, its real body key, and the Forward event time.
        cri_time = "2026-01-02T03:04:05.123456789Z"
        envelope = {"_p": "F", "stream": "stderr", "time": cri_time, "fixture_time": cri_time}
        (root / "records").write_text(
            "".join(json.dumps({**envelope, **r}) + "\n" for r in records)
        )
        (root / "cri.log").write_text(
            f"{cri_time} stderr P I0102 03:04:05.123456       1 utils.go:75] GRPC call: /csi.v1.\n"
            f"{cri_time} stderr F Identity/GetPluginInfo\n"
            f"{cri_time} stderr P I0102 03:04:05.123456       1 utils.go:75] GRPC request: \n"
            f"{cri_time} stderr F synthetic-private-marker\n"
            f"{cri_time} stderr F " + klog("E", MOUNT_ERROR) + "\n"
            + klog("I", RPC) + "\n"
            + "2026-02-31T12:00:00.123456789Z stderr F " + klog("I", RPC) + "\n"
        )
        # Stand in only for the API lookup on the CRI input; both inputs take the real admission path.
        labels = ", ".join(f'["{k}"]="{v}"' for k, v in metadata["labels"].items())
        (root / "enrich.lua").write_text(
            "function enrich(_, ts, record)\n"
            f' record.kubernetes = {{namespace_name="{metadata["namespace_name"]}", pod_name="cri-fixture", '
            f'container_name="azurelustre", host="test", labels={{{labels}}}}}\n'
            " return 2, ts, record\nend\n"
        )
        (root / "parsers.conf").write_text(
            "[PARSER]\n    Name fixture\n    Format json\n    Time_Key fixture_time\n"
            "    Time_Format %Y-%m-%dT%H:%M:%S.%L%z\n"
        )
        (root / "sources.conf").write_text(
            "[SERVICE]\n    Flush 1\n    Grace 3\n    Log_Level error\n"
            "    Parsers_File /test/parsers.conf\n"
            "[INPUT]\n    Name tail\n    Tag kube.test\n    Path /test/records\n"
            "    Parser fixture\n    Read_from_Head On\n"
            + tail
            + "[FILTER]\n    Name lua\n    Match kube.cri\n    Script /test/enrich.lua\n    Call enrich\n"
            "[INPUT]\n    Name fluentbit_metrics\n    Tag counters\n    Scrape_Interval 1\n"
            f"[INPUT]\n    Name forward\n    Listen 127.0.0.1\n    Port {port}\n    Tag_Prefix received.\n"
            "[OUTPUT]\n    Name stdout\n    Match counters\n"
            "[INPUT]\n    Name dummy\n    Tag finish\n    Interval_Sec 5\n    Samples 1\n"
            "[OUTPUT]\n    Name exit\n    Match finish\n    Flush_Count 1\n"
            + "".join(filters)
            + forward
            + f"\n[OUTPUT]\n    Name stdout\n    Match received.{match}\n    Format json_lines\n"
        )
        cmd = [
            "docker",
            "run",
            "--rm",
            "--cidfile",
            str(root / "test.cid"),
            "--user",
            f"{os.getuid()}:{os.getgid()}",
            "--network",
            "none",
            "--read-only",
            "--cap-drop",
            "ALL",
            "--security-opt",
            "no-new-privileges",
            "--mount",
            f"type=bind,src={directory},dst=/test,readonly",
            "--mount",
            f"type=bind,src={root}/geneva-messages.lua,dst=/fluent-bit/etc/geneva-messages.lua,readonly",
            "--entrypoint",
            "/fluent-bit/bin/fluent-bit",
            image,
            "-q",
            "-c",
            "/test/sources.conf",
        ]
        try:
            result = subprocess.run(
                cmd, capture_output=True, text=True, timeout=30, check=False
            )
        finally:
            cid = root / "test.cid"
            if cid.exists() and re.fullmatch(r"[a-f0-9]{64}", cid.read_text().strip()):
                subprocess.run(
                    ["docker", "rm", "-f", cid.read_text().strip()],
                    capture_output=True,
                    check=False,
                )
        if result.returncode:
            raise RuntimeError(result.stderr)
        assert "synthetic-private-marker" not in result.stdout + result.stderr
        counters = {}
        for alias, count in re.findall(
            r'fluentbit_filter_drop_records_total\{name="(geneva_\w+_rejections)"\} = (\d+)',
            result.stdout,
        ):
            counters[alias] = max(counters.get(alias, 0), int(count))
        return [
            json.loads(line)
            for line in result.stdout.splitlines()
            if line.startswith("{")
        ], counters


def klog(severity, body):
    return f"{severity}0102 03:04:05.123456       1 main.go:75] {body}"


RPC = "GRPC call: /csi.v1.Identity/GetPluginInfo"
MOUNT_ERROR = 'GRPC error: rpc error: code = Internal desc = Could not mount "synthetic-source" at "synthetic-private-marker": failure'
CASES = {
    "azurelustre": [
        (klog("I", RPC), RPC, 4),
        (
            klog("E", "GRPC error: Authorization: Bearer synthetic-private-marker"),
            "CSI RPC failed",
            2,
        ),
        (
            klog(
                "W",
                "failed to unmount lustre server: /customer/synthetic-private-marker",
            ),
            "CSI unmount failed",
            3,
        ),
    ],
    "lustre-loader": [
        (
            "Fri Jan  2 03:04:05 UTC 2026 Enabled Lustre client kernel modules.",
            "Lustre client modules loaded",
            4,
        ),
        (
            "Fri Jan  2 03:04:05 AM UTC 2026 Cannot find any ethernet network interface",
            "No ethernet interface for LNet",
            2,
        ),
    ],
    "liveness-probe": [
        (
            klog("E", '"Health check failed" err="synthetic-private-marker"'),
            "CSI health check failed",
            2,
        )
    ],
    "csi-provisioner": [
        (klog("I", "successfully acquired lease synthetic-private-marker"), "Provisioner acquired leader lease", 4),
        (
            klog(
                "F", "Error getting CSI driver capabilities: synthetic-private-marker"
            ),
            "Provisioner could not get driver capabilities",
            1,
        ),
    ],
    "node-driver-registrar": [
        (
            klog(
                "I",
                '"Registration Server started" socketPath="/synthetic-private-marker"',
            ),
            "CSI registration server started",
            4,
        ),
    ],
}


def verify(rendered, scenario):
    data = subprocess.check_output(
        ["yq", "eval-all", "-o=json", "-I=0", ".", rendered], text=True
    )
    objects = [json.loads(line) for line in data.splitlines() if line != "null"]
    data = next(o["data"] for o in objects if "fluent-bit.conf" in o.get("data", {}))
    paths = re.search(r"(?m)^\s*Path\s+(\S+)$", data["fluent-bit.conf"])[1].split(",")
    assert len(set(paths)) == len(paths), (
        "overlapping truncated prefixes must not duplicate input paths"
    )
    workload_key = "app.kubernetes.io/component"
    records, expected, workloads = [], [], set()
    source_rejections, message_rejections = (
        1,
        3,
    )  # Unenriched record below; real CRI request dump, bare line and invalid date.
    for obj in objects:
        component = obj["metadata"].get("labels", {}).get(workload_key)
        if obj["kind"] not in ("DaemonSet", "Deployment") or component not in (
            "controller",
            "node",
        ):
            continue
        name, namespace = obj["metadata"]["name"], obj["metadata"]["namespace"]
        # ReplicaSet and DaemonSet both use Kubernetes' generated-name limit.
        base = name + ("-1234567890-" if component == "controller" else "-")
        pod = base[:58] + "bcdfg"
        labels = obj["spec"]["template"]["metadata"]["labels"]
        workloads.add((component, labels.get("flavor")))
        if scenario == "truncation" and labels.get("flavor") == "azurelinux3":
            assert len(name) == 61 and not pod.startswith(name)
        approved = ("azurelustre", "liveness-probe") + (
            ("csi-provisioner",)
            if component == "controller"
            else ("lustre-loader", "node-driver-registrar")
        )
        spec = obj["spec"]["template"]["spec"]
        actual = {
            c["name"] for c in spec.get("initContainers", []) + spec["containers"]
        }
        assert set(approved) <= actual, f"{name}: approved sources absent from pod"
        metadata = {
            "namespace_name": namespace,
            "pod_name": pod,
            "container_name": "azurelustre",
            "labels": labels,
            "host": "test",
        }
        for container in approved:
            filename = (
                f"/var/log/containers/{pod}_{namespace}_{container}-{'a' * 64}.log"
            )
            assert sum(fnmatch.fnmatchcase(filename, p) for p in paths) == 1, filename
            for other in (
                filename.replace(f"_{namespace}_", "_other_"),
                filename.replace(f"/{pod}_", "/unrelated-pod_"),
                filename.replace(f"_{container}-", "_debug-sidecar-"),
            ):
                assert not any(fnmatch.fnmatchcase(other, p) for p in paths), other
            for body, message, level in CASES[container]:
                records.append(
                    {
                        "log": body,
                        "kubernetes": {**metadata, "container_name": container},
                        "Level": "critical",
                        "Message": "synthetic-private-marker",
                        "ClusterResourceId": "synthetic-private-marker",
                        "extra": "synthetic-private-marker",
                    }
                )
                expected.append((message, level, container, pod))

        rejected = [
            {
                "log": klog(
                    "I", 'GRPC request: {"starting_token":"synthetic-private-marker"}'
                )
            },
            {
                "log": klog(
                    "I",
                    "GRPC response: https://example.invalid/?sig=synthetic-private-marker",
                )
            },
            {
                "log": klog(
                    "E", "GRPC error: detail\nAuthorization: synthetic-private-marker"
                )
            },
            {"log": klog("I", RPC + "/synthetic-private-marker")},
            {"log": klog("I", RPC), "message": "second body"},
            {"log": klog("E", "GRPC error: partial"), "_p": "P"},
            {"log": klog("I", RPC), "multiline_truncated": True},
            {"log": klog("I", RPC), "stream": "unknown"},
            {"log": klog("I", RPC), "time": "2025-01-02T03:04:05.123456789Z"},
            {"message": {"Message": RPC, "Level": 4}},
            {"log": '{"msg":"synthetic-private-marker"}'},
            {"Message": RPC, "Level": 4, "GenevaCatalog": "accepted"},
            {"log": klog("I", '"Registration Server started" socketPath="/x"')},
            {"log": klog("I", RPC), "kubernetes": {**metadata, "host": ""}},
        ]
        records.extend({"kubernetes": metadata, **r} for r in rejected)
        message_rejections += len(rejected)

        wrong_pair = "lustre-loader" if component == "controller" else "csi-provisioner"
        for override in (
            {"container_name": "azurelustre-injected"},
            {"container_name": wrong_pair},
            {"namespace_name": "other"},
            {"labels": {}},
            {"labels": {**labels, "app.kubernetes.io/instance": "other"}},
            {"labels": {**labels, "app.kubernetes.io/name": "other"}},
            {"labels": {**labels, workload_key: "geneva-mds"}},
        ):
            records.append(
                {
                    "log": klog("I", RPC),
                    "kubernetes": {**metadata, **override},
                    "ContainerName": "azurelustre",
                }
            )
            source_rejections += 1
        if component == "node":
            records.append(
                {
                    "log": "must-drop",
                    "kubernetes": {
                        **metadata,
                        "labels": {**labels, "flavor": "unknown"},
                    },
                }
            )
            source_rejections += 1
    assert workloads == {
        ("controller", None),
        ("node", "azurelinux3"),
        ("node", "jammy"),
        ("node", "noble"),
    }, workloads
    if (
        scenario in ("truncation", "long-fullname")
        and os.environ.get("VERIFY_GENEVA_RUNTIME") == "1"
    ):
        image = next(
            c["image"]
            for o in objects
            if o["kind"] == "DaemonSet"
            for c in o["spec"]["template"]["spec"]["containers"]
            if c["name"] == "fluent-bit"
        )
        records.append(
            {"log": klog("I", RPC), "ContainerName": "azurelustre", "Message": RPC}
        )
        rows, counters = run_filters(data, image, records, metadata)
        expected.append((RPC, 4, "azurelustre", "cri-fixture"))
        expected.append(("CSI mount failed", 2, "azurelustre", "cri-fixture"))
        for row in rows:
            assert type(row["Level"]) is int
            assert set(row) == {
                "date",
                "ServiceName",
                "LogSourceName",
                "Level",
                "Message",
                "Region",
                "ClusterResourceId",
                "ExtensionResourceId",
                "Node",
                "PodName",
                "NamespaceName",
                "ContainerName",
            }
            if row["PodName"] == "cri-fixture":
                assert row["date"] == 1767323045, row["date"]
        assert counters == {
            "geneva_source_rejections": source_rejections,
            "geneva_message_rejections": message_rejections,
        }, counters
        got = Counter(
            (r["Message"], r["Level"], r["ContainerName"], r["PodName"]) for r in rows
        )
        assert got == Counter(expected), (
            f"unexpected={got - Counter(expected)}; missing={Counter(expected) - got}"
        )
        if scenario == "truncation":
            # Protected-mode Lua failures may return the input unchanged; never trust a supplied marker.
            failed = {
                **data,
                "geneva-messages.lua": 'function sanitize() error("fixture-policy-error") end',
            }
            spoofed = {
                "log": klog("I", RPC),
                "Message": "synthetic-private-marker",
                "GenevaCatalog": "accepted",
                "kubernetes": metadata,
            }
            rows, counters = run_filters(failed, image, [spoofed], metadata)
            assert not rows and counters["geneva_message_rejections"] == 6, counters


if __name__ == "__main__":
    verify(*sys.argv[1:])
