#!/bin/sh
set -eu

while true; do
  sed 's/^/stackpier-smoke-binary /' smoke-data/message.txt
  sleep 10
done
