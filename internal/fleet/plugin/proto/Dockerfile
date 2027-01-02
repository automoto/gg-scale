# Generates fleet.pb.go and fleet_grpc.pb.go with no protoc on the host:
# `make proto-docker`. The versions are the ones in the headers of the
# committed files; a change of one changes those headers.
FROM golang:1.27.5-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50
RUN apt-get update \
    && apt-get install -y --no-install-recommends protobuf-compiler=3.21.12-11+deb13u1 \
    && rm -rf /var/lib/apt/lists/*
RUN GOBIN=/usr/local/bin go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12 \
    && GOBIN=/usr/local/bin go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2
WORKDIR /src
