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


def fluent_bit(
    image, directory, config, *mounts, tmp="type=tmpfs,dst=/tmp,tmpfs-size=67108864"
):
    # Run offline and unprivileged; /tmp stands in for the pod's emptyDir.
    cid = Path(directory) / "test.cid"
    try:
        result = subprocess.run(
            [
                "docker",
                "run",
                "--rm",
                "--cidfile",
                str(cid),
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
                *mounts,
                "--mount",
                tmp,
                "--entrypoint",
                "/fluent-bit/bin/fluent-bit",
                image,
                "-q",
                "-c",
                f"/test/{config}",
            ],
            capture_output=True,
            text=True,
            timeout=30,
            check=False,
        )
    finally:
        if cid.exists():
            if re.fullmatch(r"[a-f0-9]{64}", cid.read_text().strip()):
                subprocess.run(
                    ["docker", "rm", "-f", cid.read_text().strip()],
                    capture_output=True,
                    check=False,
                )
            cid.unlink()
    if result.returncode:
        raise RuntimeError(result.stderr)
    return result


def check_tail_resume(data, image):
    # The tail DB survives a container restart, but the CRI join does not.
    sections = re.split(r"(?m)(?=^\[)", data["fluent-bit.conf"])
    tail = next(
        s
        for s in sections
        if s.startswith("[INPUT]") and re.search(r"(?m)^\s*Name\s+tail$", s)
    )
    tail = re.sub(r"(?m)^([ \t]*Path[ \t]+).+$", r"\g<1>/var/log/containers/*.log", tail)
    redaction = "".join(
        s
        for s in sections
        if s.startswith("[FILTER]")
        and re.search(r"(?m)^\s*(Name\s+lua|Alias\s+geneva_message_rejections)$", s)
    )
    with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory() as tmp:
        root = Path(directory)
        log = root / "pods" / "ns_pod_uid" / "azurelustre" / "0.log"
        log.parent.mkdir(parents=True)
        (root / "containers").mkdir()
        (root / "containers" / f"pod_ns_azurelustre-{'a' * 64}.log").symlink_to(
            "../pods/ns_pod_uid/azurelustre/0.log"
        )
        (root / "geneva-redaction.lua").write_text(data["geneva-redaction.lua"])
        (root / "resume.conf").write_text(
            "[SERVICE]\n    Flush 1\n    Grace 1\n    Log_Level error\n"
            + tail
            + "[INPUT]\n    Name dummy\n    Tag finish\n    Interval_Sec 6\n    Samples 1\n"
            "[FILTER]\n    Name modify\n    Match kube.*\n"
            "    Add kubernetes_namespace_name ns\n    Add kubernetes_pod_name pod\n"
            "    Add kubernetes_host test\n    Add ContainerName azurelustre\n"
            + redaction
            + "[OUTPUT]\n    Name exit\n    Match finish\n    Flush_Count 1\n"
            "[OUTPUT]\n    Name stdout\n    Match kube.*\n    Format json_lines\n"
        )
        runs = []
        busy = "x" * 16384
        for frames in (
            ("stderr F before restart", f"stdout P unfinished {SECRET}"),
            (
                "stderr F after restart",
                f"stdout F {SECRET}",
                "stdout F recovered",
                # A busy stream must not invalidate the other stream's boundary.
                *([f"stderr F {busy}"] * 4),
                "stdout F sparse\r",
                "stdout F continued\r",
            ),
        ):
            with log.open("a") as f:
                for frame in frames:
                    f.write(f"2026-01-02T03:04:05.123456789Z {frame}\n")
            result = fluent_bit(
                image,
                directory,
                "resume.conf",
                "--mount",
                f"type=bind,src={root},dst=/var/log,readonly",
                "--mount",
                f"type=bind,src={root}/geneva-redaction.lua,dst=/fluent-bit/etc/geneva-redaction.lua,readonly",
                tmp=f"type=bind,src={tmp},dst=/tmp",
            )
            assert SECRET not in result.stdout + result.stderr
            runs.append(
                [
                    json.loads(line)["Message"]
                    for line in result.stdout.splitlines()
                    if line.startswith("{")
                ]
            )
        assert runs == [
            ["before restart"],
            ["after restart", "recovered", *([busy] * 4), "sparse", "continued"],
        ], [[message[:64] for message in run] for run in runs]


def run_filters(data, image, records, metadata):
    # Replace live Kubernetes enrichment and the remote receiver. Keep the
    # real tail input settings, source filters, tag rewrite and Forward
    # serialization.
    sections = re.split(r"(?m)(?=^\[)", data["fluent-bit.conf"])
    service = next(s for s in sections if s.startswith("[SERVICE]"))
    # Keep the chart's filesystem queue; a tmpfs stands in for the pod's /tmp emptyDir.
    storage = "".join(
        f"    {line}\n"
        for line in re.findall(r"(?m)^[ \t]*((?:storage|scheduler)\.\S+[ \t].*)$", service)
    )
    tail = next(
        s
        for s in sections
        if s.startswith("[INPUT]") and re.search(r"(?m)^\s*Name\s+tail$", s)
    )
    # Point the chart's tail input at the CRI fixture. The container is
    # read-only, so leave out the offset database.
    tail = re.sub(r"(?m)^[ \t]*DB(\.\S+)?[ \t].*\n", "", tail)
    cri_path = f"/var/log/containers/cri-fixture_{metadata['namespace_name']}_azurelustre-{'a' * 64}.log"
    tail = re.sub(r"(?m)^([ \t]*Path[ \t]+).+$", rf"\g<1>{cri_path}", tail)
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
        (root / "geneva-redaction.lua").write_text(data["geneva-redaction.lua"])
        # Also exercise CRI assembly, its real body key, and the Forward event time.
        cri_time = "2026-01-02T03:04:05.123456789Z"
        envelope = {"_p": "F", "stream": "stderr", "time": cri_time, "fixture_time": cri_time, "cri_offset": 0}
        (root / "records").write_text(
            "".join(json.dumps({**envelope, **r}) + "\n" for r in records)
        )
        rpc = klog("I", RPC)
        (root / "cri.log").write_text(
            f"{cri_time} stderr P {rpc[:-22]}\n"
            f"{cri_time} stderr F {rpc[-22:]}\n"
            # Fluent Bit truncates 15 and 30 ns to 14 and 29. Exercise both
            # a split credential and a complete frame on the other stream.
            f"2026-01-02T03:04:05.000000015Z stderr P {CRI_REQUEST[:-5]}\n"
            f"2026-01-02T03:04:05.000000030Z stdout F {klog('E', MOUNT_ERROR)}\n"
            f'{cri_time} stderr P {CRI_REQUEST[-5:]}"{SECRET[:7]}\n'
            f'2026-01-02T03:04:06.123456789Z stderr F {SECRET[7:]}"}}\n'
            f"{cri_time} stderr F {SECRET}\n"
            f"{rpc}\n"
            f"2026-02-31T12:00:00.123456789Z stderr F {rpc}\n"
        )
        # Stand in for the API lookup and simulate a parser truncation in event metadata.
        labels = ", ".join(f'["{k}"]="{v}"' for k, v in metadata["labels"].items())
        (root / "enrich.lua").write_text(
            "function enrich(tag, ts, group, meta, record)\n"
            f' if record.log == "{SECRET}" then meta.multiline_truncated = true end\n'
            f' record.kubernetes = {{namespace_name="{metadata["namespace_name"]}", pod_name="cri-fixture", '
            f'container_name="azurelustre", host="test", labels={{{labels}}}}}\n'
            " return 2, ts, meta, record\nend\n"
        )
        (root / "parsers.conf").write_text(
            "[PARSER]\n    Name fixture\n    Format json\n    Time_Key fixture_time\n"
            "    Time_Format %Y-%m-%dT%H:%M:%S.%L%z\n"
        )
        (root / "sources.conf").write_text(
            "[SERVICE]\n    Flush 1\n    Grace 3\n    Log_Level error\n"
            + storage
            + "    Parsers_File /test/parsers.conf\n"
            "[INPUT]\n    Name tail\n    Tag kube.test\n    Path /test/records\n"
            "    Parser fixture\n    Read_from_Head On\n"
            + tail
            + "[FILTER]\n    Name lua\n    Match kube.var.log.containers.*\n    Script /test/enrich.lua\n    Call enrich\n"
            "[INPUT]\n    Name fluentbit_metrics\n    Tag counters\n    Scrape_Interval 1\n"
            f"[INPUT]\n    Name forward\n    Listen 127.0.0.1\n    Port {port}\n    Tag_Prefix received.\n"
            "[INPUT]\n    Name dummy\n    Tag finish\n    Interval_Sec 5\n    Samples 1\n"
            "[OUTPUT]\n    Name exit\n    Match finish\n    Flush_Count 1\n"
            + "".join(filters)
            + forward
            # A single stdout writer keeps counter text from splitting long records.
            + f"\n[OUTPUT]\n    Name stdout\n    Match_Regex ^(counters|received\\.{match})$\n"
            "    Format json_lines\n"
        )
        result = fluent_bit(
            image,
            directory,
            "sources.conf",
            "--mount",
            f"type=bind,src={root}/cri.log,dst={cri_path},readonly",
            "--mount",
            f"type=bind,src={root}/geneva-redaction.lua,dst=/fluent-bit/etc/geneva-redaction.lua,readonly",
        )
        assert SECRET not in result.stdout + result.stderr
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


SECRET, CONTEXT = "synthetic-private-marker", "synthetic-context-marker"
RPC = "GRPC call: /csi.v1.Identity/GetPluginInfo"
MOUNT_ERROR = (
    "GRPC error: rpc error: code = Internal desc = Could not mount "
    f'"10.0.0.4@tcp:/lustrefs" at "/var/lib/kubelet/pods/{CONTEXT}/mount": failure'
)
CRI_REQUEST = klog("I", f'GRPC request: {{"name":"{CONTEXT}","password":')
JWT = f"eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ4In0.{SECRET}"
# Redaction must stay linear in line length: retrying a pattern at every "eyJ"
# or letter of this run would delay the following records past the exit.
LONG = klog("I", "eyJ" * 5667)


def redacts(line, span):
    """Return a line and its forwarded form, in which only span is replaced."""
    return line, line.replace(span, "[REDACTED]")


# (CRI line, forwarded Message if changed, Level[, extra CRI fields]). Names,
# paths, addresses and resource IDs are kept; only credential values change.
CASES = {
    "azurelustre": [
        (klog("I", RPC), None, 4),
        (klog("W", f"failed to unmount lustre server: /var/lib/kubelet/pods/{CONTEXT}/mount"), None, 3),
        (
            klog(
                "I",
                f"/subscriptions/{CONTEXT}/resourceGroups/rg/providers/"
                f"Microsoft.StorageCache/amlFilesystems/{CONTEXT} at 10.0.0.4@tcp:/lustrefs",
            ),
            None,
            4,
        ),
        (klog("I", f'GRPC request: {{"secrets":"***stripped***","volume_id":"{CONTEXT}"}}'), None, 4),
        (klog("E", f"secretName={CONTEXT} failed to get token: context deadline exceeded"), None, 2),
        # Go wraps errors as "<context>: <cause>"; these are not credentials.
        (klog("E", f"oauth2: cannot fetch token: {CONTEXT}"), None, 2),
        (klog("E", f"GRPC error: token: {CONTEXT}"), None, 2),
        (klog("E", f"DefaultAzureCredential: failed to acquire a token: {CONTEXT}"), None, 2),
        (klog("E", f'err="ManagedIdentityCredential: {CONTEXT}"'), None, 2),
        (klog("E", f"credentials: failed to append certificates: {CONTEXT}"), None, 2),
        (klog("E", f"proto: PodSignature: illegal tag {CONTEXT}"), None, 2),
        (*redacts(klog("I", f"token: {SECRET}"), SECRET), 4),
        (*redacts(f"  - storageAccountKey: {SECRET}", SECRET), 4),
        (*redacts(f'env: AZURE_CLIENT_SECRET: "{SECRET}"', SECRET), 4),
        (*redacts(f"x-ms-encryption-key: {SECRET}", SECRET), 4),
        (*redacts(klog("I", f"Cookie: a={SECRET}; auth={SECRET}"), f"a={SECRET}; auth={SECRET}"), 4),
        (*redacts(klog("I", f"passphrase={SECRET},{SECRET} user={CONTEXT}"), f"{SECRET},{SECRET}"), 4),
        (*redacts(klog("I", f"client_assertion={SECRET})x&scope={CONTEXT}"), f"{SECRET})x"), 4),
        (*redacts(klog("I", f"{{Name:{CONTEXT} Password:{SECRET}}} (password={SECRET})"), SECRET), 4),
        (*redacts(f"+ tool -password {SECRET} -client-secret {SECRET} -tenant {CONTEXT}", SECRET), 4),
        (*redacts(klog("E", f"GRPC error: Authorization: Bearer {SECRET}"), f"Bearer {SECRET}"), 2),
        (
            klog("E", f"GRPC error: detail\nAuthorization: {SECRET}"),
            klog("E", "GRPC error: detail\\x0AAuthorization: [REDACTED]"),
            2,
        ),
        (
            *redacts(
                klog("I", f"GET https://{CONTEXT}.blob.core.windows.net/c?sv=2022-11-02&sig={SECRET}"),
                SECRET,
            ),
            4,
        ),
        (
            *redacts(
                klog("E", f"AccountName={CONTEXT};AccountKey={SECRET};EndpointSuffix=core.windows.net"),
                SECRET,
            ),
            2,
        ),
        (*redacts(klog("I", f'mount options="flock,password={SECRET}" target={CONTEXT}'), SECRET), 4),
        (*redacts(f'{{"msg":"refreshed","access_token":"{SECRET}","tenant":"{CONTEXT}"}}', SECRET), 4),
        (
            *redacts(
                klog("I", f'request="{{\\"client_secret\\":\\"{SECRET}\\",\\"name\\":\\"{CONTEXT}\\"}}"'),
                SECRET,
            ),
            4,
        ),
        (*redacts(klog("I", f"Secrets:map[password:{SECRET}] Name:{CONTEXT}"), f"map[password:{SECRET}]"), 4),
        (*redacts(f"+ az login --client-secret {SECRET} --tenant {CONTEXT}", SECRET), 4),
        (*redacts(klog("E", f"Get https://{CONTEXT}:{SECRET}@registry.invalid/v2/: denied"), SECRET), 2),
        (*redacts(klog("I", f"assertion {JWT} for {CONTEXT}"), JWT), 4),
        (
            *redacts(
                klog("E", f'bad key "-----BEGIN PRIVATE KEY-----\\n{SECRET}\\n-----END PRIVATE KEY-----"'),
                f"\\n{SECRET}\\n",
            ),
            2,
        ),
        # A key printed over several lines stays redacted until its END line.
        (klog("I", "loaded key: -----BEGIN RSA PRIVATE KEY-----"), None, 4),
        (SECRET, "[REDACTED]", 4),
        ("-----END RSA PRIVATE KEY-----", None, 4),
        ("\x1b[31mfailed\x1b[0m\tretrying", "\\x1B[31mfailed\\x1B[0m\tretrying", 4),
        (LONG, LONG[:16384] + " [truncated]", 4, {"multiline_truncated": False}),
    ],
    "lustre-loader": [
        ("Fri Jan  2 03:04:05 UTC 2026 Enabled Lustre client kernel modules.", None, 4),
        ("Fri Jan  2 03:04:05 AM UTC 2026 Cannot find any ethernet network interface", None, 2),
        (
            "Fri Jan  2 03:04:05 UTC 2026 LNet module not loaded; deferring recovery to sidecar restart.",
            None,
            3,
        ),
        (f"Installing kmod-lustre for kernel {CONTEXT}", None, 4),
    ],
    "liveness-probe": [
        (klog("E", f'"Health check failed" err="dial unix /csi/{CONTEXT}.sock"'), None, 2),
    ],
    "csi-provisioner": [
        (klog("I", f"successfully acquired lease kube-system/{CONTEXT}"), None, 4),
        (klog("F", f"Error getting CSI driver capabilities: {CONTEXT}"), None, 1),
    ],
    "node-driver-registrar": [
        (
            klog("I", f'"Registration Server started" socketPath="/var/lib/kubelet/plugins/{CONTEXT}/csi.sock"'),
            None,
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
    )  # Unenriched record below; truncated event, bare CRI line and invalid CRI date.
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
            for body, message, level, *extra in CASES[container]:
                records.append(
                    {
                        "log": body,
                        "kubernetes": {**metadata, "container_name": container},
                        "Level": "critical",
                        "Message": SECRET,
                        "ClusterResourceId": SECRET,
                        "extra": SECRET,
                        **(extra[0] if extra else {}),
                    }
                )
                expected.append((body if message is None else message, level, container, pod))

        rejected = [
            {"log": klog("I", RPC), "message": "second body"},
            {"log": klog("I", RPC), "_p": "X"},
            # A timed-out prefix and a suffix at offset zero after rotation.
            {"log": SECRET, "_p": "P", "cri_offset": 100},
            {"log": SECRET, "_p": "F", "cri_offset": 0},
            {"log": SECRET, "logtag": "P"},
            {"log": SECRET, "multiline_truncated": True},
            {"log": klog("I", RPC), "stream": "unknown"},
            {"log": klog("I", RPC), "time": "2025-01-02T03:04:05.123456789Z"},
            # Neither neighbor rounds to the fixture envelope's 123456789 ns.
            {"log": SECRET, "time": "2026-01-02T03:04:05.123456788Z"},
            {"log": SECRET, "time": "2026-01-02T03:04:05.123456790Z"},
            {"log": SECRET, "time": "2026-01-02T03:04:05.1234567890Z"},
            {"message": {"Message": RPC, "Level": 4}},
            {"Message": SECRET, "Level": 4, "GenevaRedaction": "applied"},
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
        expected.append((klog("I", RPC), 4, "azurelustre", "cri-fixture"))
        expected.append((CRI_REQUEST + '"[REDACTED]"}', 4, "azurelustre", "cri-fixture"))
        expected.append((klog("E", MOUNT_ERROR), 2, "azurelustre", "cri-fixture"))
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
            check_tail_resume(data, image)
            # Protected-mode Lua failures may return the input unchanged; never trust a supplied marker.
            failed = {
                **data,
                "geneva-redaction.lua": 'function redact() error("fixture-policy-error") end',
            }
            spoofed = {
                "log": klog("I", RPC),
                "Message": SECRET,
                "GenevaRedaction": "applied",
                "kubernetes": metadata,
            }
            rows, counters = run_filters(failed, image, [spoofed], metadata)
            assert not rows and counters["geneva_message_rejections"] == 7, counters


if __name__ == "__main__":
    verify(*sys.argv[1:])
