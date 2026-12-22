#!/usr/bin/env bash
# Sourced by Hive. Limit exported variables to the configuration subprocess.
(
    export CUSTOM_URL CUSTOM_TEMPLATE CUSTOM_PASS CUSTOM_USER_CONFIG WORKER_NAME
    python3 "$(dirname -- "${BASH_SOURCE[0]}")/hive.py" config
)
