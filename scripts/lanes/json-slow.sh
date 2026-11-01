#!/bin/sh
# 15 slowest top-level tests per package: seconds, package, test.
jq -r 'select((.Action=="pass" or .Action=="fail") and .Test and (.Test|contains("/")|not)) | [.Elapsed, .Package, .Test] | @tsv' "$1" | sort -t "$(printf '\t')" -k1,1 -rn | awk -F'\t' 'n[$2]++ < 15' | sort -t "$(printf '\t')" -k2,2 -k1,1rn
