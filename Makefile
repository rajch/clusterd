PROTO_DIR := proto/network/v1
GEN_DIR   := pkg/proto/network/v1
MODULE    := github.com/rajch/clusterd

.PHONY: proto build lint

proto:
	mkdir -p $(GEN_DIR)
	protoc \
		--go_out=. \
		--go_opt=module=$(MODULE) \
		--go-grpc_out=. \
		--go-grpc_opt=module=$(MODULE) \
		$(PROTO_DIR)/network.proto

build:
	go build ./cmd/clusterd ./cmd/clusterdctl

lint:
	golangci-lint run ./...
