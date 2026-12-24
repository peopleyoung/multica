#!/usr/bin/env python3
"""Verify cleanup ownership and retention without touching the Docker daemon."""

import importlib.util
import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

DIRECTORY = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("cleanup", DIRECTORY / "cleanup.py")
cleanup = importlib.util.module_from_spec(spec)
spec.loader.exec_module(cleanup)


def image(identifier, service="backend", created="2026-12-01T00:00:00Z", tags=None, owner="multica-harness"):
    return {
        "Id": identifier, "Created": created,
        "RepoTags": tags if tags is not None else [f"{cleanup.REPOSITORIES[service]}:{identifier}"],
        "Config": {"Labels": {cleanup.PROJECT_LABEL: owner, cleanup.SERVICE_LABEL: service}},
    }


def container(identifier, image_id, name=None, status="exited", owner="multica-harness", service="backend"):
    return {
        "Id": identifier, "Image": image_id, "Name": "/" + (name or identifier),
        "State": {"Status": status, "Running": status in {"running", "paused", "restarting"}},
        "Config": {"Labels": {cleanup.PROJECT_LABEL: owner, cleanup.SERVICE_LABEL: service}},
    }


class RetentionTests(unittest.TestCase):
    def setUp(self):
        self.images = [image("old"), image("current", created="2026-12-02T00:00:00Z"),
                       image("newest", created="2026-12-03T00:00:00Z"), image("web", service="frontend")]
        self.config = {"services": {"backend": {"image": "multica-harness-backend:current"},
                                    "frontend": {"image": "multica-harness-web:web"}}}

    def plan(self, containers=None):
        return cleanup.plan_cleanup(self.config, containers or [], self.images)

    def test_retains_current_configuration_and_newest_successful_build(self):
        self.assertEqual([item["id"] for item in self.plan()["images"]], ["old"])

    def test_removes_old_candidate_containers_and_all_old_image_aliases(self):
        self.images[0]["RepoTags"].append("multica-harness-backend-recovery:old")
        plan = self.plan([container("candidate", "old", status="created")])
        self.assertEqual(plan["containers"], ["candidate"])
        self.assertEqual(plan["images"][0]["references"], self.images[0]["RepoTags"])

    def test_keeps_running_paused_restarting_and_canonical_stopped_containers(self):
        for state in ["running", "paused", "restarting"]:
            with self.subTest(state=state):
                plan = self.plan([container("active", "old", status=state)])
                self.assertEqual(plan, {"containers": [], "images": []})
        plan = self.plan([container("stopped", "old", name="multica-harness-backend-1")])
        self.assertEqual(plan, {"containers": [], "images": []})

    def test_preserves_images_referenced_by_other_projects_and_stopped_containers(self):
        plan = self.plan([container("other", "old", owner="unrelated")])
        self.assertEqual(plan, {"containers": [], "images": []})

    def test_never_removes_database_or_proxy_containers(self):
        plan = self.plan([container("database", "old", status="created", service="postgres"),
                          container("proxy", "old", service="proxy")])
        self.assertEqual(plan, {"containers": [], "images": []})

    def test_foreign_repository_alias_protects_shared_image(self):
        self.images[0]["RepoTags"].append("other-app:stable")
        self.assertEqual(self.plan()["images"], [])

    def test_unrelated_dangling_and_prefix_lookalike_images_are_not_owned(self):
        self.images.extend([
            {"Id": "dangling", "Created": "2026-01-01", "RepoTags": [], "Config": {"Labels": None}},
            image("foreign", tags=["another-app:old"], owner="other"),
            image("lookalike", tags=["multica-harness-backend2:old"], owner="other"),
        ])
        self.assertEqual([item["id"] for item in self.plan()["images"]], ["old"])

    def test_labeled_dangling_project_image_is_removed(self):
        self.images[0]["RepoTags"] = []
        self.assertEqual(self.plan()["images"], [{"id": "old", "references": ["old"]}])

    def test_missing_configured_image_or_service_fails_before_any_deletion(self):
        self.config["services"]["backend"]["image"] = "missing:latest"
        with self.assertRaises(RuntimeError):
            self.plan()
        del self.config["services"]["backend"]
        with self.assertRaises(RuntimeError):
            self.plan()

    def test_current_digests_and_custom_container_names_are_retained(self):
        self.images[1]["RepoDigests"] = ["multica-harness-backend@sha256:current"]
        self.config["services"]["backend"] = {"image": "multica-harness-backend@sha256:current", "container_name": "custom"}
        plan = self.plan([container("custom", "old")])
        self.assertEqual(plan, {"containers": [], "images": []})


class ComposeHookTests(unittest.TestCase):
    def test_cleanup_runs_only_after_successful_build_or_waited_deployment(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            binaries = root / "bin"
            binaries.mkdir()
            log = root / "calls.jsonl"
            env_file = root / "deployment.env"
            env_file.write_text("MULTICA_IMAGE_TAG=test\n")
            for executable in ["docker", "python3"]:
                stub = binaries / executable
                stub.write_text("#!/usr/bin/python3\nimport json,os,sys\n"
                                "with open(os.environ['CLEANUP_TEST_LOG'],'a') as out: out.write(json.dumps([os.path.basename(sys.argv[0]), *sys.argv[1:]])+'\\n')\n"
                                "sys.exit(int(os.environ.get('CLEANUP_TEST_DOCKER_EXIT','0')) if os.path.basename(sys.argv[0])=='docker' else 0)\n")
                stub.chmod(0o755)
            env = {**os.environ, "PATH": f"{binaries}:{os.environ['PATH']}",
                   "MULTICA_HARNESS_ENV_FILE": str(env_file), "CLEANUP_TEST_LOG": str(log)}
            for args, exit_code, expect_cleanup, skip_cleanup in [
                (["build"], 0, True, False), (["build", "frontend"], 1, False, False),
                (["up", "-d", "--wait"], 0, True, False), (["up", "-d", "--wait"], 1, False, False),
                (["up", "-d"], 0, False, False), (["ps"], 0, False, False), (["config", "--format", "json"], 0, False, False),
                (["build", "--help"], 0, False, False), (["build", "--dry-run"], 0, False, False),
                (["up", "--wait", "--help"], 0, False, False),
                (["up", "-d", "--wait"], 0, False, True),
            ]:
                with self.subTest(args=args, exit=exit_code):
                    log.write_text("")
                    result = subprocess.run(["bash", str(DIRECTORY / "compose.sh"), *args],
                                            env={**env, "CLEANUP_TEST_DOCKER_EXIT": str(exit_code),
                                                 "MULTICA_HARNESS_SKIP_CLEANUP": "1" if skip_cleanup else ""}, capture_output=True)
                    calls = [json.loads(line) for line in log.read_text().splitlines()]
                    self.assertEqual(result.returncode, exit_code)
                    self.assertEqual(any(call[0] == "python3" for call in calls), expect_cleanup)
                    self.assertIn("--project-name", calls[0])
                    self.assertEqual(calls[0][calls[0].index("--project-name") + 1], "multica-harness")


if __name__ == "__main__":
    unittest.main()
