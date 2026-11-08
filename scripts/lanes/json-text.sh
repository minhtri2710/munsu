#!/bin/sh
# Plain go test text from -json events: build output, package lines, and the output of failed
# tests only.
jq -js 'map(select(.Action=="fail" and .Test) | .Package+" "+.Test) as $f
  | .[] | select(.Action=="build-output" or (.Action=="output" and (.Test==null or ((.Package+" "+.Test) as $k | any($f[]; $k==. or ($k|startswith(.+"/"))))))) | .Output' "$1"
