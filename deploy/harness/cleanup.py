#!/usr/bin/env python3
"""Remove obsolete application containers and images belonging to this deployment."""

import argparse
import json
import subprocess
import sys
from pathlib import Path

PROJECT = "multica-harness"
APP_SERVICES = {"backend", "frontend"}
REPOSITORIES = {"backend": "multica-harness-backend", "frontend": "multica-harness-web"}
PROJECT_LABEL = "com.docker.compose.project"
SERVICE_LABEL = "com.docker.compose.service"


def docker_json(*arguments):
    result = subprocess.run(["docker", *arguments], capture_output=True, text=True)
    if result.returncode:
        # Inspect output and Compose configuration can contain credentials.
        raise RuntimeError(f"Docker command failed: {' '.join(arguments[:2])}")
    return json.loads(result.stdout)


def repository(reference):
    return reference.split("@", 1)[0].rsplit(":", 1)[0]


def owned_repository(reference, service):
    name = repository(reference)
    base = REPOSITORIES[service]
    return name == base or name.startswith(base + "-")


def image_service(image):
    labels = image.get("Config", {}).get("Labels") or {}
    owner = labels.get(PROJECT_LABEL)
    if owner and owner != PROJECT:
        return None
    service = labels.get(SERVICE_LABEL)
    tags = image.get("RepoTags") or []
    if owner == PROJECT and service in APP_SERVICES:
        return service
    for candidate in APP_SERVICES:
        if tags and all(owned_repository(tag, candidate) for tag in tags):
            return candidate
    return None


def plan_cleanup(config, containers, images):
    """Plan first; never delete volumes, live containers, or another project's tags."""
    by_id = {image["Id"]: image for image in images}
    by_reference = {
        reference: image["Id"]
        for image in images
        for reference in (image.get("RepoTags") or []) + (image.get("RepoDigests") or [])
    }
    protected = set()
    canonical_names = set()
    services = config.get("services", {})
    for service in APP_SERVICES:
        if service not in services:
            raise RuntimeError(f"Missing application service: {service}")
        reference = services[service].get("image", "")
        if reference in by_reference:
            protected.add(by_reference[reference])
        else:
            raise RuntimeError(f"Configured {service} image is not present locally; cleanup skipped")
        canonical_names.add(services[service].get("container_name", f"{PROJECT}-{service}-1"))

    candidates = {image["Id"]: image_service(image) for image in images}
    for service in APP_SERVICES:
        versions = [image for image in images if candidates[image["Id"]] == service]
        if versions:
            newest = max(versions, key=lambda image: (image["Created"], image["Id"]))
            protected.add(newest["Id"])

    obsolete_containers = []
    for container in containers:
        labels = container.get("Config", {}).get("Labels") or {}
        state = container.get("State", {})
        name = container.get("Name", "").lstrip("/")
        if (labels.get(PROJECT_LABEL) == PROJECT
                and labels.get(SERVICE_LABEL) in APP_SERVICES
                and state.get("Status") in {"created", "exited", "dead"}
                and not state.get("Running")
                and name not in canonical_names):
            obsolete_containers.append(container["Id"])

    removed = set(obsolete_containers)
    for container in containers:
        if container["Id"] not in removed:
            protected.add(container["Image"])

    obsolete_images = []
    for image_id, service in candidates.items():
        if not service or image_id in protected:
            continue
        image = by_id[image_id]
        tags = image.get("RepoTags") or []
        # An operator may deliberately share an image under another repository.
        if any(not owned_repository(tag, service) for tag in tags):
            continue
        obsolete_images.append({"id": image_id, "references": tags or [image_id]})
    return {"containers": obsolete_containers, "images": obsolete_images}


def inspect_all(kind):
    result = subprocess.run(["docker", kind, "ls", "--all", "--quiet", "--no-trunc"], capture_output=True, text=True)
    if result.returncode:
        raise RuntimeError(f"Cannot list Docker {kind}s")
    identifiers = sorted(set(result.stdout.split()))
    return docker_json(kind, "inspect", *identifiers) if identifiers else []


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dry-run", action="store_true", help="Show the cleanup plan without deleting resources")
    args = parser.parse_args()
    compose = Path(__file__).with_name("compose.sh")
    result = subprocess.run([str(compose), "config", "--format", "json"], capture_output=True, text=True)
    if result.returncode:
        raise RuntimeError("Cannot resolve deployment configuration")
    config = json.loads(result.stdout)
    if config.get("name") != PROJECT:
        raise RuntimeError("Unexpected Compose project; cleanup skipped")
    plan = plan_cleanup(config, inspect_all("container"), inspect_all("image"))
    print(json.dumps({"project": PROJECT, "dryRun": args.dry_run, **plan}, indent=2), flush=True)
    if args.dry_run:
        return
    for identifier in plan["containers"]:
        # No force and no volume removal: a concurrently started container survives.
        subprocess.run(["docker", "container", "rm", identifier], check=True)
    for image in plan["images"]:
        # Docker itself refuses removal if a container started using the image.
        subprocess.run(["docker", "image", "rm", *image["references"]], check=True)


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, ValueError, subprocess.CalledProcessError) as error:
        print(f"Deployment cleanup failed: {error}", file=sys.stderr)
        sys.exit(1)
