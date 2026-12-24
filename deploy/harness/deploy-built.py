#!/usr/bin/env python3
"""Deploy prebuilt harness images, verify live traffic, then prune old images."""

import datetime
import fcntl
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import time


ROOT = Path(__file__).resolve().parents[2]
RUNTIME = Path.home() / ".local/lib/multica-harness"
SERVICE = "multica-daemon-harness.service"
OLD_ENV = ROOT / "deploy/harness/.env"


class Deployment:
    def __init__(self, version: str, release: Path):
        self.version = version
        self.release = release.resolve()
        self.previous_env = self.release / "previous.env"
        self.candidate_env = self.release / "candidate.env"
        self.candidate = {**os.environ, "MULTICA_HARNESS_ENV_FILE": str(self.candidate_env), "MULTICA_HARNESS_SKIP_CLEANUP": "1"}
        self.previous = {**os.environ, "MULTICA_HARNESS_ENV_FILE": str(self.previous_env), "MULTICA_HARNESS_SKIP_CLEANUP": "1"}
        self.log_path = self.release / "cutover.log"
        self.log = self.log_path.open("w", buffering=1)
        self.original_env = OLD_ENV.read_bytes()
        self.runtime_was_switched = False
        self.daemon_stopped = False
        self.images = json.loads((self.release / "previous-images.json").read_text())
        self.counts_before = json.loads((self.release / "counts-before.json").read_text())
        self.lock_file = (ROOT / ".multica/harness-deploy/deployment.lock").open("w")
        fcntl.flock(self.lock_file, fcntl.LOCK_EX | fcntl.LOCK_NB)

    def run(self, args, *, env=None, capture=False, stream=None, check=True):
        result = subprocess.run(
            args,
            cwd=ROOT,
            env=env,
            text=True,
            stdout=stream if stream is not None else subprocess.PIPE if capture else self.log,
            stderr=subprocess.PIPE if capture else subprocess.STDOUT if stream is None else self.log,
        )
        if check and result.returncode:
            detail = " (details are recorded in the protected rollout log)" if not capture else ""
            raise RuntimeError(f"Command failed with exit {result.returncode}: {args[0]}{detail}")
        return result

    def compose(self, args, env=None, **kwargs):
        return self.run(["bash", "deploy/harness/compose.sh", *args], env=env, **kwargs)

    def sql(self, statement):
        # Run the query over stdin; psql credentials stay in the container environment.
        result = subprocess.run(
            ["bash", "deploy/harness/compose.sh", "exec", "-T", "postgres", "sh", "-ec",
             "exec psql -v ON_ERROR_STOP=1 -U \"$POSTGRES_USER\" -d \"$POSTGRES_DB\" -At"],
            cwd=ROOT, text=True, input=statement, capture_output=True, check=True,
        )
        return result.stdout.strip()

    def active_tasks(self):
        return int(self.sql("SELECT count(*) FROM agent_task_queue WHERE status IN ('running','dispatched','waiting_local_directory');"))

    def assert_images_healthy(self):
        for service, repository in [("backend", "multica-harness-backend"), ("frontend", "multica-harness-web")]:
            reference = f"{repository}:{self.version}"
            expected = subprocess.check_output(["docker", "image", "inspect", reference, "--format", "{{.Id}}"], text=True).strip()
            container = json.loads(subprocess.check_output(["docker", "inspect", f"multica-harness-{service}-1"], text=True))[0]
            if container["Image"] != expected or container["State"].get("Health", {}).get("Status") != "healthy":
                raise RuntimeError(f"{service} is not healthy on its candidate image")

    def await_heartbeat(self):
        workspace = json.loads((Path.home() / ".multica/profiles/harness/config.json").read_text())["workspace_id"]
        statement = (
            "SELECT count(*) FROM agent_runtime WHERE provider='native' AND workspace_id='" + workspace +
            "' AND status='online' AND last_seen_at>now()-interval '30 seconds';"
        )
        for _ in range(20):
            if int(self.sql(statement)) > 0:
                return True
            time.sleep(2)
        return False

    def write_env(self, contents, name):
        target = OLD_ENV.with_name(name)
        target.write_bytes(contents)
        target.chmod(0o600)
        target.replace(OLD_ENV)

    def rollback(self):
        print("Deployment validation failed; restoring the previous version.", file=sys.stderr, flush=True)
        if self.runtime_was_switched:
            self.run(["systemctl", "--user", "stop", SERVICE], check=False)
            live = RUNTIME / "bin"
            old = RUNTIME / ("bin.previous-" + self.version)
            failed = RUNTIME / ("bin.failed-" + self.version)
            if live.exists():
                live.rename(failed)
            old.rename(live)
            shutil.rmtree(failed, ignore_errors=True)
        self.compose(["up", "-d", "--no-deps", "--no-build", "--pull", "never", "--wait", "--wait-timeout", "300", "backend", "frontend"], self.previous)
        self.start_proxy(self.previous)
        if OLD_ENV.read_bytes() != self.original_env:
            self.write_env(self.original_env, ".env.restore")
        if self.daemon_stopped:
            self.run(["systemctl", "--user", "start", SERVICE])

    def start_proxy(self, env):
        self.compose(["start", "proxy"], env)
        self.compose(["exec", "-T", "proxy", "nginx", "-s", "reload"], env)

    def deploy(self):
        if len(self.images) != 2:
            raise RuntimeError("Expected saved backend and frontend image IDs before deployment")
        for item in self.images:
            actual = subprocess.check_output(["docker", "image", "inspect", item["id"], "--format", "{{.Id}}"], text=True).strip()
            if actual != item["id"]:
                raise RuntimeError(f"Saved image ID is unavailable: {item['name']}")
        self.compose(["config", "--quiet"], self.candidate)
        for repository in ["multica-harness-backend", "multica-harness-web"]:
            subprocess.run(["docker", "image", "inspect", f"{repository}:{self.version}"], check=True, capture_output=True)
        if OLD_ENV.read_bytes() != self.original_env:
            raise RuntimeError("Deployment configuration changed during the build")
        if self.active_tasks() != 0:
            raise RuntimeError("Active tasks exist; deployment would interrupt them")

        self.run(["systemctl", "--user", "stop", SERVICE])
        self.daemon_stopped = True
        try:
            if self.active_tasks() != 0:
                raise RuntimeError("A task started at the maintenance boundary")
            runtime_candidate = RUNTIME / ("bin.candidate-" + self.version)
            runtime_previous = RUNTIME / ("bin.previous-" + self.version)
            shutil.rmtree(runtime_candidate, ignore_errors=True)
            runtime_candidate.mkdir(mode=0o700)
            shutil.copy2(ROOT / ".multica/harness-deploy/backend/bin/multica", runtime_candidate / "multica")
            shutil.copytree(ROOT / ".multica/harness-deploy/backend/bin/harness-runtime", runtime_candidate / "harness-runtime")
            self.run([str(runtime_candidate / "multica"), "version"])
            manifest = json.loads((runtime_candidate / "harness-runtime/manifest.json").read_text())
            if manifest.get("harness_version") != "0.2.2-alpha.2" or manifest.get("node_version") != "24.9.0":
                raise RuntimeError("The candidate runtime package manifest is unexpected")
            if self.active_tasks() != 0:
                raise RuntimeError("A task started before maintenance")

            self.compose(["stop", "backend", "frontend"])
            with (self.release / "backup/database-cutover.dump").open("wb") as dump:
                self.compose(["exec", "-T", "postgres", "sh", "-ec", "exec pg_dump -U \"$POSTGRES_USER\" -d \"$POSTGRES_DB\" -Fc"], stream=dump)
            (self.release / "backup/database-cutover.dump").chmod(0o600)
            self.compose(["up", "-d", "--no-deps", "--no-build", "--pull", "never", "--wait", "--wait-timeout", "300", "backend", "frontend"], self.candidate)
            self.start_proxy(self.candidate)
            self.run(["curl", "--noproxy", "*", "--max-time", "15", "-fsS", "http://172.16.66.249:23000/readyz"])
            self.assert_images_healthy()
            self.run(["node", str(self.release / "verify-live.cjs")])
            if self.original_env != OLD_ENV.read_bytes():
                raise RuntimeError("Deployment configuration changed during service validation")

            live = RUNTIME / "bin"
            live.rename(runtime_previous)
            runtime_candidate.rename(live)
            self.runtime_was_switched = True
            self.run(["systemctl", "--user", "start", SERVICE])
            for _ in range(20):
                pid = int(subprocess.check_output(["systemctl", "--user", "show", "-p", "MainPID", "--value", SERVICE], text=True).strip())
                if pid > 0 and Path(f"/proc/{pid}/exe").resolve() == live / "multica":
                    break
                time.sleep(1)
            else:
                raise RuntimeError("The daemon did not start the candidate CLI")
            digest = hashlib.sha256((live / "multica").read_bytes()).hexdigest()
            if hashlib.sha256(Path(f"/proc/{pid}/exe").read_bytes()).hexdigest() != digest:
                raise RuntimeError("The running daemon binary does not match the installed CLI")
            if not self.await_heartbeat():
                raise RuntimeError("The candidate daemon did not report a fresh online heartbeat")
            self.assert_images_healthy()
            counts = json.loads(self.sql("SELECT json_build_object('issues',(SELECT count(*) FROM issue),'runs',(SELECT count(*) FROM agent_task_queue),'messages',(SELECT count(*) FROM chat_message),'sessions',(SELECT count(*) FROM chat_session),'assets',(SELECT count(*) FROM asset),'workspaces',(SELECT count(*) FROM workspace));"))
            if counts != self.counts_before:
                raise RuntimeError("Business record counts changed during deployment")
            self.write_env(self.candidate_env.read_bytes(), ".env.promote")
            (self.release / "deployed-at").write_text(datetime.datetime.now(datetime.timezone.utc).isoformat() + "\n")
            result = {
                "version": self.version,
                "images": [{"service": service, "id": subprocess.check_output(["docker", "image", "inspect", f"multica-harness-{service if service == 'backend' else 'web'}:{self.version}", "--format", "{{.Id}}"], text=True).strip()} for service in ["backend", "frontend"]],
                "previous_images": self.images,
                "daemon_pid": pid,
                "daemon_sha256": digest,
                "runtime_manifest": manifest,
                "native_heartbeat": "fresh online",
                "counts": counts,
                "browser_verification": "login, image import, rectangle annotation, local draft restore and JSON export passed",
                "deployed_at": datetime.datetime.now(datetime.timezone.utc).isoformat(),
            }
            (self.release / "release.json").write_text(json.dumps(result, indent=2) + "\n")
            print("Live deployment checks passed; promoting the new deployment configuration.", flush=True)
        except BaseException:
            self.rollback()
            raise
        # Now that the new version is healthy and selected, remove only its superseded images.
        cleanup = self.run(["python3", "deploy/harness/cleanup.py"], check=False, capture=True)
        (self.release / "image-cleanup.json").write_text(cleanup.stdout + cleanup.stderr)
        if cleanup.returncode:
            print("The new deployment is healthy; image cleanup did not complete. See the private rollout log.", file=sys.stderr)
            return 1
        print("Old application images were pruned after verification.", flush=True)
        cache = self.run(["docker", "buildx", "prune", "--filter", "until=168h", "--force"], check=False, capture=True)
        (self.release / "build-cache-prune.txt").write_text(cache.stdout + cache.stderr)
        if cache.returncode:
            print("The deployment is healthy; build-cache pruning was unavailable.", file=sys.stderr)
            self.log.close()
            return 1
        self.log.close()
        return 0


if __name__ == "__main__":
    if len(sys.argv) != 3:
        raise SystemExit("usage: deploy-built.py VERSION ROLLOUT_DIRECTORY")
    try:
        raise SystemExit(Deployment(sys.argv[1], Path(sys.argv[2])).deploy())
    except (OSError, ValueError, RuntimeError, subprocess.CalledProcessError) as error:
        print(f"Deployment failed: {error}", file=sys.stderr)
        raise SystemExit(1)
