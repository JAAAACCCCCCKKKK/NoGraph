# Regenerates every service's gRPC stubs from the contracts in this directory.
#
# Needs buf and the two Go plugins on PATH:
#
#   go install github.com/bufbuild/buf/cmd/buf@latest
#   go install google.golang.org/protobuf/cmd/protoc-gen-go@latest
#   go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest
#
# Each service gets only the contracts it serves or calls, written into its own
# internal/pb so that it keeps building from its own directory alone.

$ErrorActionPreference = 'Stop'
Set-Location $PSScriptRoot

# Auth serves its own contract, calls nobody, and publishes token events -
# only those: the other events are not its to send or receive.
buf generate --template buf.gen.auth.yaml --path nograph/auth --path nograph/events/v1/token.proto
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

# Forum and chat each serve one contract, call the other two, and consume
# events.
buf generate --template buf.gen.forum.yaml
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

buf generate --template buf.gen.chat.yaml
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
