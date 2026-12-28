"""Looks at a finished package the way the marketplaces do, as far as that is possible without them."""
from __future__ import annotations

import re
import subprocess
from pathlib import Path
from typing import Any, Dict, List

import yaml

from chart import PASSWORDS, Image

EVERYTHING = Path(__file__).resolve().parent.parent / "helm" / "ci-values.yaml"
SECRET_WORDS = re.compile(r"(password|secretkey|accesskey|apikey|token|privatekey)$", re.I)


def helm(*args: str) -> str:
    done = subprocess.run(["helm", *args], capture_output=True, text=True, timeout=120)
    if done.returncode:
        raise RuntimeError(f"helm {args[0]}: {(done.stderr or done.stdout).strip()[-1500:]}")
    return done.stdout


def package(cloud: str, folder: Path, images: List[Image], registry: str) -> List[str]:
    """Everything that is wrong. Empty: nothing was found."""
    wrong: List[str] = []
    wrong += [f"{p.relative_to(folder)} is a link" for p in folder.rglob("*") if p.is_symlink()]
    wrong += [f"{p.relative_to(folder)} is an archive" for p in folder.rglob("*.tgz")]
    if yaml.safe_load((folder / "Chart.yaml").read_text(encoding="utf-8")).get("dependencies") or (folder / "charts").exists():
        wrong.append("The chart has other charts in it")
    wrong += _values(yaml.safe_load((folder / "values.yaml").read_text(encoding="utf-8")))
    for path in folder.rglob("*"):
        if path.is_file() and path.suffix in (".yaml", ".tpl", ".properties", ".py", ".sql"):
            text = path.read_text(encoding="utf-8")
            wrong += [f"{path.relative_to(folder)} still names {i.source}" for i in images if i.source in text]
    # Twice: as a customer gets it, and with every part switched on.
    everything = ["-f", str(EVERYTHING), "--set", "controlPlane.secrets.secretName=dcraft-secrets,nessie.backend.jdbc.existingSecret=nessie-db,committer.enabled=false"]
    for name, more in (("as it comes", []), ("with everything on", everything)):
        try:
            helm("lint", str(folder), *more)
            made = [d for d in yaml.safe_load_all(helm("template", "dcraft", str(folder), "-n", "dcraft", *more)) if d]
        except RuntimeError as exc:
            wrong.append(f"{name}: {exc}")
            continue
        wrong += [f"{name}: {w}" for w in _manifests(cloud, made, images, registry)]
    return sorted(set(wrong))


def _values(values: Any, path: str = "") -> List[str]:
    if not isinstance(values, dict):
        return []
    wrong = []
    for key, value in values.items():
        if not isinstance(value, dict) and (key in PASSWORDS or SECRET_WORDS.search(key)):
            wrong.append(f"values.yaml asks for a password in {path}{key}")
        wrong += _values(value, f"{path}{key}.")
    return wrong


def _manifests(cloud: str, made: List[Dict[str, Any]], images: List[Image], registry: str) -> List[str]:
    wrong = []
    sources = {i.source.split("@")[0].rsplit(":", 1)[0] for i in images}
    for doc in made:
        name = f"{doc['kind']} {doc['metadata']['name']}"
        if doc["kind"] == "Secret":
            wrong.append(f"{name}: a password would go through the chart")
        if cloud == "google" and doc["kind"] in ("ServiceAccount", "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding"):
            wrong.append(f"{name}: Google makes accounts and rights itself")
        pod = ((doc.get("spec") or {}).get("template") or {}) if doc["kind"] in ("Deployment", "StatefulSet", "DaemonSet", "Job") else {}
        if not pod:
            continue
        labels = pod["metadata"]["labels"]
        if cloud == "azure" and labels.get("azure-extensions-usage-release-identifier") != "dcraft":
            wrong.append(f"{name}: the label that Microsoft counts by is missing")
        if cloud == "google" and not labels.get("goog-partner-solution"):
            wrong.append(f"{name}: the label goog-partner-solution is missing")
        spec = pod["spec"]
        for c in spec["containers"] + (spec.get("initContainers") or []):
            if c["image"] != registry and not c["image"].startswith((f"{registry}/", f"{registry}:")):
                wrong.append(f"{name}: {c['image']} comes from somewhere else")
            wrong += [f"{name}: a setting names {e['value']}" for e in c.get("env") or [] if any(str(e.get("value", "")).startswith(f"{s}:") for s in sources)]
            if not (c.get("resources") or {}).get("requests", {}).get("cpu"):
                wrong.append(f"{name}: no CPU request")
            if not {**(spec.get("securityContext") or {}), **(c.get("securityContext") or {})}.get("runAsNonRoot"):
                wrong.append(f"{name}: may run as root")
    return wrong
