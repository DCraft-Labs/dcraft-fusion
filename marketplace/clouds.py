"""What each marketplace wants around the chart."""
from __future__ import annotations

import io
import json
import re
import shutil
import tarfile
from pathlib import Path
from typing import Any, Dict, List, Tuple

import yaml

from chart import Copy, PackageError

HERE = Path(__file__).resolve().parent
PLAIN = re.compile(r"[A-Za-z0-9][A-Za-z0-9 ./_-]*")
NEEDS = {
    "aws": ("registry",),
    "azure": ("registry", "publisher"),
    "google": ("registry", "service_name", "solution_label", "partner_id", "product_id", "partner_name"),
}
SETTINGS: List[Dict[str, str]] = yaml.safe_load((HERE / "settings.yaml").read_text(encoding="utf-8"))
PODS = r"^    metadata:\n      labels:$"  # the labels of every pod
TEST_DATABASE = "postgres:16-alpine"
WORKER_ACCOUNT = r'\{\{ (\$root)?\.Release\.Name \}\}-cdc-worker-sa'


def listing(path: Path, cloud: str) -> Dict[str, str]:
    """The names from the seller portal. They end up in files and commands, so only plain characters pass."""
    whole = yaml.safe_load(path.read_text(encoding="utf-8")) or {}
    given = whole.get(cloud) or {}
    for key in NEEDS[cloud]:
        value = given.get(key)
        if not isinstance(value, str) or not PLAIN.fullmatch(value):
            raise PackageError(f"{path.name}: {cloud}.{key} is missing or has characters that are not allowed")
        if key != "partner_name" and " " in value:
            raise PackageError(f"{path.name}: {cloud}.{key} has a space")
    if cloud == "azure" and "/" in given["registry"]:
        raise PackageError(f"{path.name}: azure.registry is the registry alone, such as name.azurecr.io")
    if cloud == "azure" and not given["registry"].endswith(".azurecr.io"):
        raise PackageError(f"{path.name}: azure.registry has to end with .azurecr.io")
    if cloud == "aws" and not re.fullmatch(r"\d{12}\.dkr\.ecr\.us-east-1\.amazonaws\.com/[a-z0-9._/-]+", given["registry"]):
        raise PackageError(f"{path.name}: aws.registry looks like 111122223333.dkr.ecr.us-east-1.amazonaws.com/seller")
    return {k: given[k] for k in NEEDS[cloud]}


def aws(copy: Copy, out: Path, names: Dict[str, str], version: str) -> List[Tuple[str, str]]:
    copy.move_images(names["registry"], version)
    lines = ["Settings to enter as override parameters of the Helm delivery option:", ""]
    lines += [f"{s['name']}\n    {s['title']}. {s['help']}\n    default: {s['default'] or '(empty)'}" for s in SETTINGS]
    lines += ["", "Kubernetes namespace: dcraft. Release name: dcraft.", "",
              "Usage instructions:", "1. kubectl create namespace dcraft", "2. ./secret.sh dcraft dcraft", "3. Install the chart into that namespace.",
              "4. kubectl port-forward -n dcraft svc/dcraft-fusion-cdc-frontend 8080:80, then open http://localhost:8080"]
    (out / "portal.txt").write_text("\n".join(lines) + "\n", encoding="utf-8")
    return [(i.source, f"{names['registry']}/{i.name}:{version}") for i in copy.images]


def azure(copy: Copy, out: Path, names: Dict[str, str], version: str) -> List[Tuple[str, str]]:
    if not re.fullmatch(r"\d+\.\d+\.\d+", version):
        raise PackageError(f"Azure takes only versions like 2.0.0, not {version}. Give one with --version")
    _azure_images(copy, names["registry"], version)
    # Microsoft counts pods by this label, and only in a pod that has it.
    copy.swap_everywhere(PODS, "\\g<0>\n        azure-extensions-usage-release-identifier: {{ $.Release.Name }}")
    chart_name = copy.folder.name
    (out / "manifest.yaml").write_text(yaml.safe_dump({
        "applicationName": f"com.{names['publisher'].lower()}.fusion", "publisher": names["publisher"],
        "description": "Copies changes of databases and applications to a lake, and guards the data there", "version": version,
        "helmChart": f"./{chart_name}", "clusterArmTemplate": "./mainTemplate.json", "uiDefinition": "./createUIDefinition.json",
        "registryServer": names["registry"], "extensionRegistrationParameters": {"defaultScope": "cluster", "namespace": "dcraft"},
    }, sort_keys=False), encoding="utf-8")
    _azure_forms(out)
    return [(i.source, f"{names['registry']}/{i.name}:{version}") for i in copy.images]


def _key(name: str) -> str:
    first, *rest = name.split("-")
    return first + "".join(r.capitalize() for r in rest)


def _azure_images(copy: Copy, registry: str, version: str) -> None:
    """Microsoft copies the images to its own registry and changes global.azure.images; templates may read nothing else."""
    for image in copy.images:
        if image.whole:
            copy.swap("values.yaml", f"image: {image.source}\n", f"image: {{repository: {_key(image.name)}}}\n")
        else:
            repository, tag = image.source.rsplit(":", 1)
            copy.repository(repository, tag, f"repository: {_key(image.name)}   # its name in global.azure.images")
    block = "".join(f"      {_key(i.name)}:\n        tag: \"{version}\"\n        image: {i.name}\n        registry: {registry}\n" for i in copy.images)
    copy.swap("values.yaml", "\nglobal:\n", f"\nglobal:\n  azure:\n    images:\n{block}")
    helpers = copy.read("templates/_helpers.tpl")
    one = ('{{- define "fusion-cdc.image" -}}\n{{- $i := index .root.Values.global.azure.images .image.repository -}}\n'
           '{{- printf "%s/%s:%s" $i.registry $i.image $i.tag -}}\n{{- end }}\n\n')
    new = {"image": one}
    for name, part in (("controlPlaneImage", "controlPlane"), ("workerImage", "cdcWorkers"), ("transformWorkerImage", "transformWorker")):
        new[name] = f'{{{{- define "fusion-cdc.{name}" -}}}}\n{{{{- include "fusion-cdc.image" (dict "root" . "image" .Values.{part}.image) -}}}}\n{{{{- end }}}}\n\n'
    for name, body in new.items():
        pattern = re.compile(rf'\{{\{{- define "fusion-cdc\.{name}" -\}}\}}\n.*?\n\{{\{{- end \}}\}}\n\n', re.S)
        helpers, n = pattern.subn(lambda _: body, helpers)
        if n != 1:
            raise PackageError(f"_helpers.tpl has no fusion-cdc.{name} any more. Adapt marketplace/clouds.py")
    copy.write("templates/_helpers.tpl", helpers)
    any_image = '{{{{ include "fusion-cdc.image" (dict "root" $ "image" {}) | quote }}}}'
    copy.swap("templates/gateway-sql.yaml", "{{ $v.image | quote }}", any_image.format("$v.image"))
    copy.swap("templates/gateway-shortcuts.yaml", "{{ $g.queryflux.image | quote }}", any_image.format("$g.queryflux.image"))
    copy.swap("templates/gateway-ai.yaml", "{{ $v.image | quote }}", any_image.format("$v.image"))
    copy.swap("templates/gateway-models.yaml", "{{ .Values.gateways.ai.agentgateway.image | quote }}", any_image.format("$.Values.gateways.ai.agentgateway.image"))
    copy.swap("templates/nessie.yaml", '"{{ .Values.nessie.image.repository }}:{{ .Values.nessie.image.tag | default .Chart.AppVersion }}"', any_image.format(".Values.nessie.image"))


def _azure_forms(out: Path) -> None:
    template = json.loads((HERE / "azure" / "mainTemplate.json").read_text(encoding="utf-8"))
    form = json.loads((HERE / "azure" / "createUIDefinition.json").read_text(encoding="utf-8"))
    extension = template["resources"][0]["properties"]["configurationSettings"]
    step = form["parameters"]["steps"][-1]
    for s in SETTINGS:
        name = s["name"].replace(".", "-")  # a parameter may not have a dot
        template["parameters"][name] = {"type": "string", "defaultValue": s["default"], "metadata": {"description": s["help"]}}
        extension[s["name"]] = f"[parameters('{name}')]"
        step["elements"].append({"name": name, "type": "Microsoft.Common.TextBox", "label": s["title"], "defaultValue": s["default"],
                                 "toolTip": s["help"], "constraints": {"required": bool(s["default"] or s.get("example"))}, "visible": True})
        form["parameters"]["outputs"][name] = f"[steps('{step['name']}')['{name}']]"
    for name, content in (("mainTemplate.json", template), ("createUIDefinition.json", form)):
        (out / name).write_text(json.dumps(content, indent=2) + "\n", encoding="utf-8")


def google(copy: Copy, out: Path, names: Dict[str, str], version: str) -> List[Tuple[str, str]]:
    main = next(i for i in copy.images if i.path == "controlPlane.image")
    rules = _google_rights(copy)
    copy.move_images(names["registry"], version)
    # The first image has the address of the listing itself, the others are below it.
    copy.swap("values.yaml", f"repository: {names['registry']}/{main.name}\n", f"repository: {names['registry']}\n")
    copy.write("templates/application.yaml", _fill("application.yaml", names, version))
    copy.swap_everywhere(PODS, f"\\g<0>\n        goog-partner-solution: {names['solution_label']}")
    whole = _fill("schema.yaml", names, version)
    schema = yaml.safe_load(whole)
    shown = schema["x-google-marketplace"]["images"] = {}
    for i in copy.images:
        shown["" if i is main else i.name] = {"properties": (
            {i.path: {"type": "FULL"}} if i.whole else {f"{i.path}.repository": {"type": "REPO_WITH_REGISTRY"}, f"{i.path}.tag": {"type": "TAG"}})}
    schema["properties"]["controlPlane.serviceAccount"]["x-google-marketplace"]["serviceAccount"]["roles"] = [
        {"type": "Role", "rulesType": "CUSTOM", "rules": rules}]
    for s in SETTINGS:
        schema["properties"][s["name"]] = {"type": "string", "title": s["title"], "description": s["help"], "default": s["default"]}
    (out / "schema.yaml").write_text(yaml.safe_dump(schema, sort_keys=False, width=140), encoding="utf-8")
    shutil.copy(HERE / "google" / "Dockerfile", out / "Dockerfile")
    _google_test(out, names["registry"], version)
    pushed = [(i.source, f"{names['registry']}:{version}" if i is main else f"{names['registry']}/{i.name}:{version}") for i in copy.images]
    return [*pushed, (TEST_DATABASE, f"{names['registry']}/test-database:{version}")]


def _fill(name: str, names: Dict[str, str], version: str) -> str:
    text = (HERE / "google" / name).read_text(encoding="utf-8")
    for key, value in {**names, "version": version}.items():
        text = text.replace(f"@{key}@", value)
    left = re.search(r"@[a-z_]+@", text)
    if left:
        raise PackageError(f"google/{name}: nothing is known for {left[0]}")
    return text


def _google_rights(copy: Copy) -> List[Dict[str, Any]]:
    """The chart may not make accounts and rights. Google makes them from the schema, with the rights the chart asks for."""
    text = copy.read("templates/serviceaccount.yaml")
    role = next((p for p in text.split("\n---\n") if "\nkind: Role\n" in p), "")
    rules = yaml.safe_load(role[role.find("rules:"):] if "\nrules:" in role else "rules: []")["rules"]
    if not rules:
        raise PackageError("serviceaccount.yaml of the chart has changed: no Role with rules. Adapt marketplace/clouds.py")
    (copy.folder / "templates" / "serviceaccount.yaml").unlink()
    copy.swap("templates/control-plane.yaml", "{{ .Release.Name }}-control-plane-sa", "{{ .Values.controlPlane.serviceAccount | quote }}")
    copy.swap("values.yaml", "\ncontrolPlane:\n", "\ncontrolPlane:\n  serviceAccount: default   # Google makes an account with the rights and names it here\n")
    # The workers need no rights and get no token.
    copy.swap_everywhere(WORKER_ACCOUNT, "default")
    copy.swap("templates/control-plane.yaml", '{{ printf "%s-cdc-worker-sa" .Release.Name | quote }}', '"default"')
    return rules


def _google_test(out: Path, registry: str, version: str) -> None:
    """Only for Google's own check: a throw-away database, a secret and a pod that asks the product whether it is well."""
    folder = out / "data-test" / "chart"
    folder.mkdir(parents=True)
    text = (HERE / "google" / "test" / "tester.yaml").read_text(encoding="utf-8").replace("@registry@", registry).replace("@version@", version)
    info = tarfile.TarInfo("chart/templates/tester.yaml")
    info.size, info.mode = len(text.encode()), 0o644
    with tarfile.open(folder / "chart.tar.gz", "w:gz") as tar:
        tar.addfile(info, io.BytesIO(text.encode()))
