#!/usr/bin/env python3
"""Narrow stdlib-only structured state/manifest helper for lifecycle scripts.

Owned by scripts/lib/state.sh and backup-state.sh. This helper is limited to
JSON state/report/manifest reads, validation, atomic mode-600 writes, and
catalog-derived service projections. Process orchestration remains in shell.
"""

from __future__ import annotations

import json
import os
import re
import sys
import tempfile
from pathlib import Path
from typing import Any

SHA256_RE = re.compile(r"^sha256:[0-9a-f]{64}$")
HEX256_RE = re.compile(r"^[0-9a-f]{64}$")
BACKUP_ID_RE = re.compile(r"^full_[A-Za-z0-9_]+$")


def die(message: str, code: int = 1) -> None:
    print(f"state_helper: {message}", file=sys.stderr)
    raise SystemExit(code)


def reject_duplicate_keys(pairs: list[tuple[str, Any]]) -> dict[str, Any]:
    result: dict[str, Any] = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"duplicate JSON key: {key}")
        result[key] = value
    return result


def load_json(path: str) -> Any:
    try:
        text = Path(path).read_text(encoding="utf-8")
    except OSError as exc:
        die(f"cannot read {path}: {exc}")
    try:
        return json.loads(text, object_pairs_hook=reject_duplicate_keys)
    except (json.JSONDecodeError, ValueError) as exc:
        die(f"invalid JSON in {path}: {exc}")
    raise AssertionError("unreachable")


def atomic_write_json(path: str, payload: dict[str, Any]) -> None:
    target = Path(path)
    target.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=f".{target.name}.", dir=str(target.parent))
    try:
        os.fchmod(fd, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            json.dump(payload, handle, separators=(",", ":"), sort_keys=False)
            handle.write("\n")
        os.replace(tmp_name, target)
        os.chmod(target, 0o600)
    except BaseException:
        try:
            os.unlink(tmp_name)
        except OSError:
            pass
        raise


def csv_items(raw: str) -> list[str]:
    if not raw:
        return []
    return [item for item in raw.split(" ") if item]


def parse_pair_args(args: list[str]) -> tuple[list[str], list[str]]:
    try:
        marker = args.index("--")
    except ValueError:
        return args, []
    return args[:marker], args[marker + 1 :]


def json_get(path: str, key: str) -> None:
    data = load_json(path)
    if not isinstance(data, dict):
        die(f"{path} is not a JSON object")
    if key not in data or data[key] is None:
        return
    value = data[key]
    if isinstance(value, list):
        for item in value:
            if isinstance(item, (dict, list)):
                print(json.dumps(item, separators=(",", ":"), sort_keys=True))
            else:
                print(item)
    elif isinstance(value, dict):
        print(json.dumps(value, separators=(",", ":"), sort_keys=True))
    elif isinstance(value, bool):
        print("true" if value else "false")
    else:
        print(value)


def write_reset(args: list[str]) -> None:
    if len(args) != 9:
        die("write-reset requires 9 arguments", 2)
    path, deployment, targets_csv, databases_csv, started_at, status, failed_at, error, recorded_at = args
    payload = {
        "deployment": deployment,
        "targets": csv_items(targets_csv),
        "databases": csv_items(databases_csv),
        "started_at": started_at,
        "status": status,
        "failed_at": failed_at or None,
        "error": error or None,
        "recorded_at": recorded_at,
    }
    atomic_write_json(path, payload)


def write_restore_report(args: list[str]) -> None:
    if len(args) != 15:
        die("write-restore-report requires 15 arguments", 2)
    (
        path,
        deployment,
        form,
        backup_id,
        selected_csv,
        status,
        started_at,
        failed_at,
        error,
        media_reconcile,
        refs_reconcile,
        key_archive,
        release,
        drift_accepted,
        recorded_at,
    ) = args
    payload = {
        "deployment": deployment,
        "form": form,
        "backupId": backup_id,
        "selectedServices": csv_items(selected_csv),
        "started_at": started_at,
        "status": status,
        "failed_at": failed_at or None,
        "error": error or None,
        "reconcile": {
            "media": media_reconcile or "skipped",
            "refs": refs_reconcile or "skipped",
            "gating": False,
        },
        "driftAccepted": drift_accepted == "true",
        "keyArchive": key_archive,
        "release": release,
        "recorded_at": recorded_at,
    }
    atomic_write_json(path, payload)


def write_target(args: list[str]) -> None:
    if len(args) not in (4, 5, 6):
        die("write-target requires 4, 5, or 6 arguments", 2)
    path, backup_id, target, started_at = args[:4]
    target_time = args[4] if len(args) >= 5 else ""
    payload = {
        "backupId": backup_id,
        "target": target,
        "targetTime": target_time or None,
        "startedAt": started_at,
    }
    if len(args) == 6:
        accept_drift = args[5]
        if accept_drift not in ("true", "false"):
            die("write-target accept-drift must be true or false", 2)
        payload["acceptDrift"] = accept_drift == "true"
    atomic_write_json(path, payload)


def catalog_data(catalog_path: str) -> dict[str, Any]:
    data = load_json(catalog_path)
    if not isinstance(data, dict) or not isinstance(data.get("services"), dict):
        die(f"catalog missing services map: {catalog_path}")
    return data


def db_service_names(catalog: dict[str, Any], names: list[str]) -> list[str]:
    services = catalog.get("services") or {}
    wanted = set(names)
    result = []
    for name, info in services.items():
        if name not in wanted:
            continue
        if not isinstance(info, dict):
            continue
        if info.get("class") not in ("core", "optional"):
            continue
        if not info.get("databaseService"):
            continue
        result.append(name)
    return sorted(set(result))


def db_service(catalog: dict[str, Any], service: str) -> str:
    services = catalog.get("services") or {}
    info = services.get(service)
    if not isinstance(info, dict) or not info.get("databaseService"):
        die(f"service {service!r} is not a database-owning service in catalog")
    return str(info["databaseService"])


def db_role(catalog: dict[str, Any], database: str) -> str:
    roles = ((catalog.get("database") or {}).get("roles") or {})
    info = roles.get(database)
    if isinstance(info, dict) and info.get("role"):
        return str(info["role"])
    return f"{database}_app"


def command_db_services(args: list[str]) -> None:
    if not args:
        die("db-services requires a catalog path", 2)
    catalog = catalog_data(args[0])
    for name in db_service_names(catalog, args[1:]):
        print(name)


def command_reset_targets(args: list[str]) -> None:
    if not args:
        die("reset-targets requires a catalog path", 2)
    catalog = catalog_data(args[0])
    for name in db_service_names(catalog, list((catalog.get("services") or {}).keys())):
        print(name)


def command_db_name(args: list[str]) -> None:
    if len(args) != 2:
        die("db-name requires catalog and service", 2)
    print(db_service(catalog_data(args[0]), args[1]))


def command_db_role(args: list[str]) -> None:
    if len(args) != 2:
        die("db-role requires catalog and database", 2)
    print(db_role(catalog_data(args[0]), args[1]))


def _active_selection_from_inventory(catalog: dict[str, Any], services: list[str]) -> list[str]:
    catalog_services = catalog.get("services") or {}
    selection = catalog.get("selection") or {}
    selectable_classes = set(selection.get("selectableClasses") or ["optional"])
    optional = sorted(
        name
        for name in services
        if name in catalog_services and catalog_services[name].get("class") == "optional"
    )
    for name in optional:
        info = catalog_services[name]
        if info.get("selectable") is not True or info.get("class") not in selectable_classes:
            die(f"manifest serviceInventory contains non-selectable service: {name}")
    # Core database services are always active and must be present.
    core_db = sorted(
        name
        for name, info in catalog_services.items()
        if info.get("class") == "core" and info.get("databaseService")
    )
    expected = sorted(set(core_db) | set(optional))
    if services != expected:
        die(
            "manifest serviceInventory must equal the canonical active database inventory "
            f"({','.join(expected)}); got {','.join(services)}"
        )
    if selection.get("enforceDependencyClosure", True):
        active = {
            name
            for name, info in catalog_services.items()
            if info.get("class") in ("core", "one_shot")
        } | set(optional)
        for name in sorted(active):
            info = catalog_services.get(name)
            if not isinstance(info, dict):
                continue
            for dep in info.get("dependsOn") or []:
                if dep not in active:
                    die(f"manifest selection violates dependency closure: {name} requires {dep}")
    return optional


def _active_image_keys(catalog: dict[str, Any], optional: list[str], form: str) -> set[str]:
    catalog_services = catalog.get("services") or {}
    if form == "k3s":
        images = (catalog.get("k3s") or {}).get("images") or {}
        keys = set(images.get("always") or [])
        optional_map = images.get("optional") or {}
        for name in optional:
            key = optional_map.get(name)
            if key:
                keys.add(key)
        return keys
    keys = set()
    for name, info in catalog_services.items():
        if info.get("class") not in ("core", "optional"):
            continue
        if info.get("class") == "optional" and name not in optional:
            continue
        key = info.get("imageKey")
        if key:
            keys.add(key)
    return keys


def _require_string_field(data: dict[str, Any], key: str) -> str:
    value = data.get(key)
    if not isinstance(value, str) or not value:
        die(f"manifest field {key} must be a non-empty string")
    return value


def _validate_media_capture(data: dict[str, Any], fields: list[str], label: str) -> None:
    value = data.get("mediaCapture")
    if not isinstance(value, dict):
        die(f"manifest {label} is missing mediaCapture")
    expected = set(fields)
    if set(value.keys()) != expected:
        die(
            f"manifest {label} mediaCapture fields must be exactly {','.join(fields)}; "
            f"got {','.join(sorted(value.keys()))}"
        )
    for key in fields:
        item = value.get(key)
        if not isinstance(item, str):
            die(f"manifest mediaCapture.{key} must be a string")
        if key != "holdId" and not item:
            die(f"manifest mediaCapture.{key} must be a non-empty string timestamp")


def validate_manifest(args: list[str]) -> None:
    if len(args) != 3:
        die("validate-manifest requires manifest, catalog, form", 2)
    manifest_path, catalog_path, form = args
    if form not in ("compose", "k3s"):
        die(f"unknown manifest form: {form}", 2)
    catalog = catalog_data(catalog_path)
    data = load_json(manifest_path)
    if not isinstance(data, dict):
        die("manifest is not a JSON object")

    common = [
        "backupId",
        "windowId",
        "captureTime",
        "startedAt",
        "completedAt",
        "writingRelease",
        "schemaInventory",
        "serviceInventory",
        "imageDigests",
        "artifacts",
        "keyArchiveEntry",
    ]
    if form == "compose":
        allowed = set(common) | {"databases", "mediaCapture"}
        required = common + ["databases"]
    else:
        allowed = set(common) | {
            "platformChartVersion",
            "appChartVersion",
            "databaseSnapshot",
            "mediaHold",
            "mediaCapture",
        }
        required = common + ["platformChartVersion", "appChartVersion", "databaseSnapshot"]

    unknown = sorted(set(data.keys()) - allowed)
    if unknown:
        for key in unknown:
            if key in ("registryCapture", "deployment"):
                die(f"manifest contains removed/forbidden field: {key}")
            die(f"manifest contains unknown field: {key}")
    for key in required:
        if key not in data:
            die(f"manifest missing required field: {key}")

    backup_id = data.get("backupId")
    if not isinstance(backup_id, str) or not BACKUP_ID_RE.match(backup_id):
        die(f"manifest backupId is not current-shape: {backup_id!r}")
    for key in ("windowId", "captureTime", "startedAt", "completedAt"):
        _require_string_field(data, key)
    writing_release = _require_string_field(data, "writingRelease")
    if form == "compose":
        parts = writing_release.split(":")
        if len(parts) != 2 or parts[0] != "compose" or not parts[1]:
            die(
                "compose manifest writingRelease must be release-only metadata "
                f"(compose:<release>), got {writing_release!r}"
            )
    else:
        parts = writing_release.split(":")
        if (
            len(parts) != 3
            or parts[0] != "k3s"
            or not parts[1].startswith("platform-")
            or not parts[2].startswith("app-")
        ):
            die(
                "k3s manifest writingRelease must be release-only metadata "
                f"(k3s:platform-<ver>:app-<ver>), got {writing_release!r}"
            )
        for key in ("platformChartVersion", "appChartVersion"):
            _require_string_field(data, key)
        snapshot = data.get("databaseSnapshot")
        if not isinstance(snapshot, dict):
            die("k3s manifest is missing databaseSnapshot")
        expected_snapshot = {
            "type",
            "stanza",
            "recoveryLabel",
            "captureTime",
            "captureStart",
            "captureEnd",
        }
        if set(snapshot.keys()) != expected_snapshot:
            die(
                "k3s manifest databaseSnapshot fields must be exactly "
                f"{','.join(sorted(expected_snapshot))}"
            )
        for key in expected_snapshot:
            if not isinstance(snapshot.get(key), str) or not snapshot[key]:
                die(f"k3s manifest databaseSnapshot.{key} must be a non-empty string")

    def inventory(field: str) -> list[str]:
        value = data.get(field)
        if not isinstance(value, list) or not value:
            die(f"manifest {field} must be a non-empty array")
        seen: set[str] = set()
        result: list[str] = []
        for item in value:
            if not isinstance(item, str) or not item:
                die(f"manifest {field} contains a non-string entry")
            if item in seen:
                die(f"manifest {field} contains duplicate service {item!r}")
            seen.add(item)
            result.append(item)
        if result != sorted(result):
            die(f"manifest {field} must be in canonical sorted order")
        return result

    services = inventory("serviceInventory")
    schemas = inventory("schemaInventory")
    if schemas != services:
        die(
            f"manifest schemaInventory ({','.join(schemas)}) does not match serviceInventory ({','.join(services)})"
        )

    catalog_services = catalog.get("services") or {}
    for service in services:
        info = catalog_services.get(service)
        if not isinstance(info, dict):
            die(f"manifest serviceInventory contains unknown service: {service}")
        if not info.get("databaseService"):
            die(f"manifest serviceInventory contains non-database service: {service}")
        if info.get("class") not in ("core", "optional"):
            die(f"manifest serviceInventory contains non-deployment service: {service}")

    optional = _active_selection_from_inventory(catalog, services)

    expected_images = _active_image_keys(catalog, optional, form)
    digests = data.get("imageDigests")
    if not isinstance(digests, dict) or not digests:
        die("manifest imageDigests must be a non-empty object")
    if set(digests.keys()) != expected_images:
        missing = sorted(expected_images - set(digests.keys()))
        extra = sorted(set(digests.keys()) - expected_images)
        die(
            "manifest imageDigests keys must match active catalog images"
            + (f" (missing: {','.join(missing)})" if missing else "")
            + (f" (extra: {','.join(extra)})" if extra else "")
        )
    for service, digest in digests.items():
        if not isinstance(service, str) or not re.match(r"^[A-Za-z0-9_-]+$", service):
            die(f"manifest imageDigests has an invalid service key: {service!r}")
        if not isinstance(digest, str) or not SHA256_RE.match(digest):
            die(f"manifest imageDigests[{service}] is not a sha256 digest")

    media_active = "media" in services
    artifacts = data.get("artifacts")
    if not isinstance(artifacts, list) or not artifacts:
        die("manifest artifacts must be a non-empty array")
    artifact_paths: list[str] = []
    for entry in artifacts:
        if not isinstance(entry, dict):
            die("manifest artifact entry is not an object")
        if set(entry.keys()) != {"path", "sha256", "size"}:
            die(f"manifest artifact entry fields must be path/sha256/size: {entry!r}")
        rel = entry.get("path")
        sha = entry.get("sha256")
        size = entry.get("size")
        if not isinstance(rel, str) or not rel:
            die("manifest artifact path is missing")
        if rel.startswith("/") or ".." in Path(rel).parts:
            die(f"manifest artifact path is unsafe: {rel}")
        if rel in artifact_paths:
            die(f"manifest artifacts contains duplicate path: {rel}")
        if not isinstance(sha, str) or not HEX256_RE.match(sha):
            die(f"manifest artifact {rel} has an invalid sha256")
        if not isinstance(size, int) or isinstance(size, bool) or size < 0:
            die(f"manifest artifact {rel} has an invalid size")
        artifact_paths.append(rel)

    paths = set(artifact_paths)
    if form == "compose":
        expected = {f"db/{service}.dump" for service in services}
    else:
        expected = {f"keys/key_archive_{backup_id}.tar.gz"}
    if media_active:
        expected.add("media/data.tar.gz")
    missing = sorted(expected - paths)
    extra = sorted(paths - expected)
    if missing:
        die(f"manifest is missing required artifacts: {', '.join(missing)}")
    if extra:
        die(f"manifest contains unexpected extra artifacts: {', '.join(extra)}")

    key_entry = data.get("keyArchiveEntry")
    if not isinstance(key_entry, str) or not key_entry or Path(key_entry).name != key_entry:
        die("manifest keyArchiveEntry must name a key catalog entry")

    if form == "compose":
        databases = data.get("databases")
        if not isinstance(databases, list) or len(databases) != len(services):
            die("compose manifest databases must contain one entry per active DB service")
        db_services = []
        for entry in databases:
            if not isinstance(entry, dict) or set(entry.keys()) != {"service", "database"}:
                die("compose manifest database entry has an invalid shape")
            svc = entry.get("service")
            db = entry.get("database")
            if not isinstance(svc, str) or not isinstance(db, str):
                die("compose manifest database entry lacks service/database")
            if svc in db_services:
                die(f"compose manifest databases contains duplicate service: {svc}")
            db_services.append(svc)
            if svc not in services:
                die(f"compose manifest databases contains unselected service: {svc}")
            if db != db_service(catalog, svc):
                die(f"compose manifest database name mismatch for {svc}: {db}")
        if sorted(db_services) != services:
            die("compose manifest databases do not match canonical serviceInventory")
        if media_active:
            _validate_media_capture(data, ["holdId", "copyStart", "copyEnd"], "compose")
        elif "mediaCapture" in data:
            die("compose manifest has mediaCapture but media is not in serviceInventory")
    else:
        if media_active:
            hold = data.get("mediaHold")
            if not isinstance(hold, dict) or set(hold.keys()) != {"holdId", "leaseSeconds"}:
                die("k3s manifest mediaHold must contain exactly holdId/leaseSeconds")
            if not isinstance(hold.get("holdId"), str) or not hold["holdId"]:
                die("k3s manifest mediaHold.holdId must be a non-empty string")
            lease = hold.get("leaseSeconds")
            if not isinstance(lease, int) or isinstance(lease, bool) or lease < 1:
                die("k3s manifest mediaHold.leaseSeconds must be a positive integer")
            _validate_media_capture(data, ["copyStart", "copyEnd"], "k3s")
        else:
            if "mediaHold" in data or "mediaCapture" in data:
                die("k3s manifest has media fields but media is not in serviceInventory")


def command_manifest_artifacts(args: list[str]) -> None:
    if len(args) != 1:
        die("manifest-artifacts requires a manifest path", 2)
    data = load_json(args[0])
    artifacts = data.get("artifacts") if isinstance(data, dict) else None
    if not isinstance(artifacts, list):
        die("manifest artifacts missing")
    for entry in artifacts:
        if not isinstance(entry, dict):
            die("manifest artifact entry is not an object")
        print(f"{entry.get('path')}|{entry.get('sha256')}|{entry.get('size')}")


def command_manifest_digests(args: list[str]) -> None:
    if len(args) != 1:
        die("manifest-digests requires a manifest path", 2)
    data = load_json(args[0])
    digests = data.get("imageDigests") if isinstance(data, dict) else None
    if not isinstance(digests, dict):
        die("manifest imageDigests missing")
    for service in sorted(digests):
        print(f"{service} {digests[service]}")


def command_artifact_info(args: list[str]) -> None:
    if len(args) != 1:
        die("artifact-info requires an entry path", 2)
    data = load_json(args[0])
    artifact = data.get("artifact") if isinstance(data, dict) else None
    if not isinstance(artifact, dict):
        # Support a full-backup manifest artifact lookup only when explicit.
        die("entry has no artifact object")
    path = artifact.get("path")
    sha = artifact.get("sha256")
    size = artifact.get("size")
    if not isinstance(path, str) or not isinstance(sha, str) or not isinstance(size, int):
        die("artifact object is malformed")
    print(f"{path}|{sha}|{size}")


def load_keys_metadata(path: str) -> dict[str, Any]:
    data = load_json(path)
    if not isinstance(data, dict):
        die(f"{path} is not a JSON object")
    return data


def command_keys_kids(args: list[str]) -> None:
    if len(args) != 1:
        die("keys-kids requires keys.json path", 2)
    data = load_keys_metadata(args[0])
    keys = data.get("keys")
    if not isinstance(keys, list):
        die("keys.json keys must be a list")
    seen: set[str] = set()
    for entry in keys:
        if not isinstance(entry, dict):
            die("keys.json keys entries must be objects")
        kid = entry.get("kid")
        if not isinstance(kid, str) or not re.match(r"^[A-Za-z0-9_-]+$", kid):
            die(f"keys.json has invalid kid: {kid!r}")
        if kid in seen:
            die(f"keys.json has duplicate kid: {kid}")
        seen.add(kid)
        print(kid)


def command_keys_active_kid(args: list[str]) -> None:
    if len(args) != 1:
        die("keys-active-kid requires keys.json path", 2)
    data = load_keys_metadata(args[0])
    active = data.get("activeKid")
    if not isinstance(active, str) or not re.match(r"^[A-Za-z0-9_-]+$", active):
        die(f"keys.json has invalid activeKid: {active!r}")
    print(active)


def command_set_bytes(args: list[str]) -> None:
    if len(args) != 2:
        die("set-bytes requires manifest and backup root", 2)
    manifest_path, backup_root = args
    manifest = load_json(manifest_path)
    if not isinstance(manifest, dict):
        die("manifest is not an object")
    total = 0
    artifacts = manifest.get("artifacts")
    if isinstance(artifacts, list):
        for entry in artifacts:
            if isinstance(entry, dict) and isinstance(entry.get("size"), int):
                total += entry["size"]
    # Count the key archive catalog artifact when referenced.
    key_entry_name = manifest.get("keyArchiveEntry")
    if isinstance(key_entry_name, str) and key_entry_name:
        key_entry_path = Path(backup_root) / "catalog" / "entries" / key_entry_name
        if key_entry_path.is_file():
            total += key_entry_path.stat().st_size
            try:
                key_entry = load_json(str(key_entry_path))
            except SystemExit:
                key_entry = {}
            artifact = key_entry.get("artifact") if isinstance(key_entry, dict) else None
            if isinstance(artifact, dict) and isinstance(artifact.get("size"), int):
                total += artifact["size"]
    backup_id = manifest.get("backupId")
    if isinstance(backup_id, str):
        full_entry = Path(backup_root) / "catalog" / "entries" / f"full-{backup_id}.json"
        if full_entry.is_file():
            total += full_entry.stat().st_size
    try:
        total += Path(manifest_path).stat().st_size
    except OSError:
        pass
    print(total)


def main(argv: list[str]) -> int:
    if len(argv) < 2:
        die(
            "usage: state_helper.py <json-get|write-reset|write-restore-report|write-target|"
            "db-services|reset-targets|db-name|db-role|validate-manifest|manifest-artifacts|"
            "manifest-digests|artifact-info|keys-kids|keys-active-kid|set-bytes> ...",
            2,
        )
    command = argv[1]
    args = argv[2:]
    if command == "json-get":
        if len(args) != 2:
            die("json-get requires file and key", 2)
        json_get(args[0], args[1])
    elif command == "write-reset":
        write_reset(args)
    elif command == "write-restore-report":
        write_restore_report(args)
    elif command == "write-target":
        write_target(args)
    elif command == "db-services":
        command_db_services(args)
    elif command == "reset-targets":
        command_reset_targets(args)
    elif command == "db-name":
        command_db_name(args)
    elif command == "db-role":
        command_db_role(args)
    elif command == "validate-manifest":
        validate_manifest(args)
    elif command == "manifest-artifacts":
        command_manifest_artifacts(args)
    elif command == "manifest-digests":
        command_manifest_digests(args)
    elif command == "artifact-info":
        command_artifact_info(args)
    elif command == "keys-kids":
        command_keys_kids(args)
    elif command == "keys-active-kid":
        command_keys_active_kid(args)
    elif command == "set-bytes":
        command_set_bytes(args)
    else:
        die(f"unknown command: {command}", 2)
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
