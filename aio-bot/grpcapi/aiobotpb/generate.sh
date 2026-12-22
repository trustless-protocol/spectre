#!/usr/bin/env bash
# Regenerates aiobot.pb.go and aiobot_grpc.pb.go from proto/. Needs protoc and these
# plugin versions on PATH (the ones relayer/proverclient/proverpb is generated with):
#   go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.11
#   go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.5.1
# Output goes through a scratch directory because the plugins write under the
# go_package path.
set -euo pipefail

cd "$(dirname "$0")"
for tool in protoc protoc-gen-go protoc-gen-go-grpc; do
  command -v "$tool" >/dev/null 2>&1 || { echo "generate: $tool not found on PATH" >&2; exit 2; }
done

out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT

protoc -I proto \
  --go_out="$out" --go_opt=module=aio-bot \
  --go-grpc_out="$out" --go-grpc_opt=module=aio-bot \
  aiobot/v1/aiobot.proto

cp "$out"/grpcapi/aiobotpb/aiobot.pb.go ./aiobot.pb.go
cp "$out"/grpcapi/aiobotpb/aiobot_grpc.pb.go ./aiobot_grpc.pb.go
