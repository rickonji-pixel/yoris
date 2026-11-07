#!/bin/sh
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$ROOT"
mkdir -p .work/home .work/gocache .work/gopath .work/tmp
export HOME="$ROOT/.work/home" GOCACHE="$ROOT/.work/gocache" GOPATH="$ROOT/.work/gopath" TMPDIR="$ROOT/.work/tmp" GOTOOLCHAIN=local PYTHONDONTWRITEBYTECODE=1
go test -race -v ./... > .work/go-tests.txt 2>&1
cat .work/go-tests.txt
go vet ./...
python3 -m unittest discover -s plugins -p 'test_plugins.py' -v > .work/plugin-tests.txt 2>&1
cat .work/plugin-tests.txt
python3 -m unittest discover -s tests -p 'test_files.py' -v > .work/files-tests.txt 2>&1
cat .work/files-tests.txt
sh scripts/build.sh
python3 scripts/smoke.py
printf '\nPASS: host tests, plugin tests, vet, real CLI integration.\nNo LLM calls were made; live Agent checks are separate.\n'
