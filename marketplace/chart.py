"""Makes a copy of the product's chart that a marketplace accepts.

The original chart stays as it is. Every change looks for the text it replaces and stops when it is gone,
so a changed chart cannot quietly give a package that still pulls from our own registry.
"""
from __future__ import annotations

import re
import shutil
from pathlib import Path
from typing import Any, Dict, List, NamedTuple

import yaml

CHART = Path(__file__).resolve().parent.parent / "helm" / "fusion-cdc"
SECRET = "dcraft-secrets"
# Settings that hold a password. A marketplace chart may not ask for one; they are in the secret.
PASSWORDS = ("smtpPassword", "jwtSecretKey", "encryptionKey", "workerSharedSecret", "personHashKey", "policydToken", "lakeReadAccessKey",
             "lakeReadSecretKey", "queryfluxAdminPassword", "duckdbPassword", "lakeMcpToken", "modelApiKey", "password", "databaseUrl", "redisUrl")


class PackageError(Exception):
    """Something that a person has to change before there can be a package."""


class Image(NamedTuple):
    path: str     # the setting in values.yaml, such as redis.image or gateways.sql.trino.image
    source: str   # where it is now, with its tag or digest
    name: str     # its name in the marketplace registry
    whole: bool   # the setting is one text, not a repository and a tag


def images(values: Dict[str, Any]) -> List[Image]:
    """Every image that the chart can start, also those of parts that are off."""
    found: List[Image] = []

    def walk(node: Any, path: str) -> None:
        if not isinstance(node, dict):
            return
        for key, value in node.items():
            here = f"{path}.{key}" if path else key
            if key == "image" and isinstance(value, str):
                found.append(Image(here, value, _name(value), True))
            elif key == "image" and isinstance(value, dict) and value.get("repository"):
                if not value.get("tag"):
                    raise PackageError(f"{here} has no tag")
                found.append(Image(here, f"{value['repository']}:{value['tag']}", _name(value["repository"]), False))
            else:
                walk(value, here)

    walk(values, "")
    names = [i.name for i in found]
    if not found or len(set(names)) != len(names):
        raise PackageError(f"The images of the chart need different names: {', '.join(sorted(names))}")
    return found


def _name(source: str) -> str:
    return source.split("@")[0].rsplit("/", 1)[-1].split(":")[0]


class Copy:
    """The changed chart, in ``folder``."""

    def __init__(self, folder: Path, chart: Path = CHART):
        shutil.copytree(chart, folder)  # follows links, so the files of gateway/ come along
        self.folder = folder
        self.values = yaml.safe_load(self.read("values.yaml"))
        self.images = images(self.values)

    def read(self, name: str) -> str:
        return (self.folder / name).read_text(encoding="utf-8")

    def write(self, name: str, text: str) -> None:
        (self.folder / name).write_text(text, encoding="utf-8")

    def swap(self, name: str, old: str, new: str, times: int = 1) -> None:
        text = self.read(name)
        if text.count(old) != times:
            raise PackageError(f"{name} of the chart has changed: {old.strip()[:80]!r} is there {text.count(old)} times, not {times}. Adapt marketplace/chart.py")
        self.write(name, text.replace(old, new))

    def swap_everywhere(self, pattern: str, new: str) -> int:
        """In all templates. Returns how often."""
        times = 0
        for path in sorted((self.folder / "templates").iterdir()):
            text, n = re.subn(pattern, new, path.read_text(encoding="utf-8"), flags=re.M)
            if n:
                path.write_text(text, encoding="utf-8")
                times += n
        if not times:
            raise PackageError(f"No template of the chart has {pattern!r} any more. Adapt marketplace/chart.py")
        return times

    def version(self, version: str) -> None:
        text = self.read("Chart.yaml")
        for key, value in (("version", version), ("appVersion", f'"{version}"')):
            text, n = re.subn(rf"^{key}: .*$", f"{key}: {value}", text, flags=re.M)
            if n != 1:
                raise PackageError(f"Chart.yaml has no line {key}:")
        self.write("Chart.yaml", text)

    def move_images(self, registry: str, version: str) -> None:
        """Every image from one registry, with the version of the listing as its tag."""
        for image in self.images:
            target = f"{registry}/{image.name}"
            if image.whole:
                self.swap("values.yaml", f"image: {image.source}\n", f"image: {target}:{version}\n")
                continue
            repository, tag = image.source.rsplit(":", 1)
            self.repository(repository, tag, f"repository: {target}", f'tag: "{version}"')

    def repository(self, repository: str, tag: str, *lines: str) -> None:
        """Puts ``lines`` in the place of ``repository:`` and the ``tag:`` below it, over comments in between."""
        pattern = rf'^( +)repository: {re.escape(repository)}\n((?: +#.*\n)*) +tag: "?{re.escape(tag)}"?\n'
        text, n = re.subn(pattern, lambda m: "".join(f"{m[1]}{line}\n" for line in lines), self.read("values.yaml"), flags=re.M)
        if n != 1:
            raise PackageError(f"values.yaml has changed around repository {repository}. Adapt marketplace/chart.py")
        self.write("values.yaml", text)

    def no_passwords(self) -> None:
        """Passwords come from a secret that the customer made, never through the chart."""
        text = self.read("values.yaml")
        for key in PASSWORDS:
            text, n = re.subn(rf'^ +{key}: "".*\n', "", text, flags=re.M)
            if not n:
                raise PackageError(f"values.yaml has no empty {key} any more. Adapt PASSWORDS in marketplace/chart.py")
        self.write("values.yaml", text)
        self.swap("values.yaml", '    secretName: ""\n    # Only for the gateways.', f"    secretName: {SECRET}\n    # Only for the gateways.")
        (self.folder / "templates" / "secrets.yaml").unlink()
        self.swap("templates/redis.yaml", "name: {{ .Release.Name }}-redis\n                  key: password",
                  'name: {{ include "fusion-cdc.secretName" . }}\n                  key: REDIS_PASSWORD')
        text = self.read("templates/nessie.yaml")
        block = re.compile(r"(\{\{- if and \(eq \.Values\.nessie\.backend\.type \"JDBC\"\).*?\}\}\n)apiVersion: v1\nkind: Secret\n.*?\n---\n", re.S)
        text, n = block.subn(r'\1{{- fail "nessie.backend.jdbc.existingSecret is required: it holds NESSIE_JDBC_URL, NESSIE_JDBC_USER and NESSIE_JDBC_PASSWORD" }}\n', text)
        if n != 1:
            raise PackageError("nessie.yaml of the chart has changed. Adapt marketplace/chart.py")
        self.write("templates/nessie.yaml", text)
