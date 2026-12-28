#!/usr/bin/env python3
"""Makes the package for a cloud marketplace. Sends nothing anywhere.

    python3 marketplace/build.py aws --listing marketplace/listing.yaml --out dist/aws [--version 2.0.0]

Then look at dist/aws, and see marketplace/README.md for what a person does next. Needs PyYAML and helm 3.19 or later.
"""
from __future__ import annotations

import argparse
import re
import shutil
import sys
from pathlib import Path

import yaml

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check  # noqa: E402
import clouds  # noqa: E402
from chart import CHART, Copy, PackageError  # noqa: E402

VERSION = re.compile(r"\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?")


def build(cloud: str, listing: Path, out: Path, version: str = "") -> Path:
    if out.exists():
        raise PackageError(f"{out} is there already. Remove it or name another folder")
    version = version or str(yaml.safe_load((CHART / "Chart.yaml").read_text(encoding="utf-8"))["version"])
    if not VERSION.fullmatch(version):
        raise PackageError(f"{version} is not a version like 2.0.0")
    names = clouds.listing(listing, cloud)
    folder = out / ("chart/fusion-cdc" if cloud == "google" else "fusion-cdc")
    out.mkdir(parents=True)
    try:
        copy = Copy(folder)
        copy.version(version)
        copy.no_passwords()
        pushes = getattr(clouds, cloud)(copy, out, names, version)
        wrong = check.package(cloud, folder, copy.images, names["registry"])
        if wrong:
            raise PackageError("The package would be refused:\n  " + "\n  ".join(wrong))
        if cloud == "aws":
            check.helm("package", str(folder), "-d", str(out))
    except BaseException:
        shutil.rmtree(out)  # half a package looks like a whole one
        raise
    (out / "images.txt").write_text("".join(f"{s} {t}\n" for s, t in pushes), encoding="utf-8")
    (out / "package.txt").write_text(f"cloud={cloud}\nversion={version}\nregistry={names['registry']}\nservice={names.get('service_name', '')}\n", encoding="utf-8")
    shutil.copy(Path(__file__).with_name("secret.sh"), out)
    return out


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("cloud", choices=sorted(clouds.NEEDS))
    p.add_argument("--listing", type=Path, required=True)
    p.add_argument("--out", type=Path, required=True)
    p.add_argument("--version", default="", help="default: the version of the chart")
    a = p.parse_args()
    try:
        out = build(a.cloud, a.listing, a.out, a.version)
    except (PackageError, RuntimeError, OSError, yaml.YAMLError) as exc:
        print(exc, file=sys.stderr)
        return 1
    n = len((out / "images.txt").read_text(encoding="utf-8").splitlines())
    print(f"{out}: the package for {a.cloud}, with {n} images still to copy. Nothing was sent. Next: marketplace/push.sh {out} scan")
    return 0


if __name__ == "__main__":
    sys.exit(main())
