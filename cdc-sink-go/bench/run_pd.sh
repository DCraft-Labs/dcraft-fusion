#!/bin/bash
. ~/vm_oci_env.sh
exec ~/poc/venv/bin/python -u ~/vm_prefill_drain.py "$@"
