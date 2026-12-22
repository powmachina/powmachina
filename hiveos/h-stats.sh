#!/usr/bin/env bash
stats=$(python3 "$(dirname -- "${BASH_SOURCE[0]}")/hive.py" stats) || stats='{"hs":[],"hs_units":"khs","ar":[0,0]}'
khs=$(printf '%s' "$stats" | python3 -c 'import json,sys; print(sum(json.load(sys.stdin)["hs"]))') || khs=0
khs2=$(printf '%s' "$stats" | python3 -c 'import json,sys; print(sum(json.load(sys.stdin).get("hs2",[])))') || khs2=0
