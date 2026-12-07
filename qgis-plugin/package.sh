#!/usr/bin/env bash
# Build an installable plugin zip: dist/safecast_simplemap-<version>.zip
set -euo pipefail
cd "$(dirname "$0")"
v=$(grep '^version=' safecast_simplemap/metadata.txt | cut -d= -f2)
mkdir -p dist
rm -f "dist/safecast_simplemap-$v.zip"
zip -rq "dist/safecast_simplemap-$v.zip" safecast_simplemap -x '*__pycache__*' '*.pyc'
echo "dist/safecast_simplemap-$v.zip"
