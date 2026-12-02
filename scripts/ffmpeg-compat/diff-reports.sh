#!/usr/bin/env bash
# Print the cases whose recorded outcome differs between two COMPAT_REPORT files
# (internal/ffmpegcompat; the plan text is left out, it follows the generated
# source, and so are "observed_*" fields, which vary run to run), and the toolchain of each. Exit 1 when any differ.
#
#   scripts/ffmpeg-compat/diff-reports.sh A.jsonl B.jsonl [LABEL_A LABEL_B]
set -euo pipefail
a=${1:?usage: diff-reports.sh A.jsonl B.jsonl [LABEL_A LABEL_B]}
b=${2:?usage: diff-reports.sh A.jsonl B.jsonl [LABEL_A LABEL_B]}
la=${3:-A}; lb=${4:-B}

norm() { grep -v '"kind":"toolchain"' "$1" | python3 -c '
import json,sys
for l in sys.stdin:
    d=json.loads(l); k=d.pop("key"); d.pop("plan",None); [d.pop(x) for x in [x for x in d if x.startswith("observed_")]]; print(k, "|", json.dumps(d, sort_keys=True))
'; }

echo "-- toolchain"
for pair in "$la:$a" "$lb:$b"; do
  { grep '"kind":"toolchain"' "${pair#*:}" || true; } | python3 -c '
import json,sys
d=json.loads(sys.stdin.read() or "{}"); d.pop("key",None); print(sys.argv[1]+":", json.dumps(d, sort_keys=True))' "${pair%%:*}"
done
echo; echo "-- cases that differ ($la <  > $lb)"
if diff <(norm "$a") <(norm "$b"); then echo "none"; else exit 1; fi
