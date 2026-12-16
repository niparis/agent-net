#!/bin/sh
# scripts/sqlc.sh: the one pinned sqlc. Every gen.go under internal/db calls it
# through go generate, from the folder that holds its sqlc.yaml:
#   sh ../../../scripts/sqlc.sh generate
# go run builds sqlc from the module cache, so go.mod and go.sum of agent-net do
# not change.
set -eu
exec go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 "$@"
