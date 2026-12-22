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

"""Tests for resources rendered by the controller and router Helm charts."""

import subprocess
import tempfile
import unittest
from pathlib import Path

import yaml

from shared import utils

REPO_ROOT = Path(utils.get_repo_root())


class HelmChartTest(unittest.TestCase):
    @staticmethod
    def _helm_binary():
        return subprocess.run(
            utils.go_tool_args("-n", "helm"),
            cwd=REPO_ROOT,
            capture_output=True,
            text=True,
            check=True,
        ).stdout.strip()

    def test_deployment_labels_render_only_on_deployment_metadata(self):
        helm_binary = self._helm_binary()
        result = subprocess.run(
            [
                helm_binary,
                "template",
                "agent-sandbox",
                str(REPO_ROOT / "helm"),
                "--set",
                "image.tag=v0.0.0-test",
                "--set",
                "deploymentLabels.team=platform",
            ],
            cwd=REPO_ROOT,
            capture_output=True,
            text=True,
            check=True,
        )
        documents = list(yaml.safe_load_all(result.stdout))
        deployment = next(
            document
            for document in documents
            if document and document["kind"] == "Deployment"
        )

        self.assertEqual(deployment["metadata"]["labels"]["team"], "platform")
        self.assertNotIn(
            "team", deployment["spec"]["template"]["metadata"]["labels"]
        )

    def test_name_labels_are_strings(self):
        helm_binary = self._helm_binary()
        for chart, name, extra_args in (
            ("helm", "123", ["--set-string", "nameOverride=123"]),
            ("sandbox-router/helm", "sandbox-router", []),
        ):
            with self.subTest(chart=chart):
                result = subprocess.run(
                    [
                        helm_binary,
                        "template",
                        "true",
                        str(REPO_ROOT / chart),
                        "--set-string",
                        "image.tag=v0.0.0-test",
                        *extra_args,
                    ],
                    cwd=REPO_ROOT,
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                resources = {
                    doc["kind"]: doc for doc in yaml.safe_load_all(result.stdout)
                    if doc and doc["kind"] in ("Deployment", "Service")
                }
                deployment = resources["Deployment"]
                service = resources["Service"]
                for resource in (deployment, service):
                    labels = resource["metadata"]["labels"]
                    self.assertEqual(labels["app.kubernetes.io/name"], name)
                    self.assertEqual(labels["app.kubernetes.io/instance"], "true")

                selector = deployment["spec"]["selector"]["matchLabels"]
                pod_labels = deployment["spec"]["template"]["metadata"]["labels"]
                self.assertEqual(service["spec"]["selector"], selector)
                self.assertEqual(
                    {key: pod_labels[key] for key in selector}, selector,
                )
                if chart == "helm":
                    self.assertEqual(selector["app.kubernetes.io/name"], name)
                    self.assertEqual(selector["app.kubernetes.io/instance"], "true")

    def test_source_chart_requires_image_tag(self):
        helm_binary = self._helm_binary()
        result = subprocess.run(
            [helm_binary, "template", "agent-sandbox", str(REPO_ROOT / "helm")],
            cwd=REPO_ROOT,
            capture_output=True,
            text=True,
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("image.tag is required", result.stderr)

    def test_packaged_chart_defaults_image_tag_to_app_version(self):
        helm_binary = self._helm_binary()
        with tempfile.TemporaryDirectory() as tmp_dir:
            subprocess.run(
                [
                    helm_binary,
                    "package",
                    str(REPO_ROOT / "helm"),
                    "--destination",
                    tmp_dir,
                    "--version",
                    "1.2.3",
                    "--app-version",
                    "v1.2.3",
                ],
                cwd=REPO_ROOT,
                capture_output=True,
                text=True,
                check=True,
            )
            tgz = str(Path(tmp_dir) / "agent-sandbox-1.2.3.tgz")
            result = subprocess.run(
                [helm_binary, "template", "agent-sandbox", tgz],
                cwd=REPO_ROOT,
                capture_output=True,
                text=True,
                check=True,
            )

        documents = list(yaml.safe_load_all(result.stdout))
        deployment = next(
            document
            for document in documents
            if document and document["kind"] == "Deployment"
        )
        self.assertEqual(
            deployment["metadata"]["labels"]["app.kubernetes.io/version"],
            "v1.2.3",
        )
        self.assertEqual(
            deployment["spec"]["template"]["spec"]["containers"][0]["image"],
            "registry.k8s.io/agent-sandbox/agent-sandbox-controller:v1.2.3",
        )


if __name__ == "__main__":
    unittest.main()
