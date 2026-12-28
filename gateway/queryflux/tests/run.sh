#!/bin/sh
# Runs the tests of the table guard with the Python and the parser of the pinned QueryFlux image.
set -e
cd "$(dirname "$0")/.."
image=$(sed -n 's/^ *image: *\(ghcr.io[^ ]*queryflux[^ ]*\)$/\1/p' compose.yaml | head -n 1)
exec docker run --rm --network none --entrypoint /opt/venv/bin/python3 -v "$PWD:/q:ro" \
    -e PYTHONDONTWRITEBYTECODE=1 "$image" -m unittest discover -s /q/tests
