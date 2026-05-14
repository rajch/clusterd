.DEFAULT_GOAL:=linux-all

SRC_FILES = internal/*/*.go internal/*/*/*.go pkg/*/*.go

out/clusterd: cmd/clusterd/*.go $(SRC_FILES)
	CGO=0 go build -o $@ ./cmd/clusterd

out/clusterdctl: cmd/clusterdctl/*.go $(SRC_FILES)
	CGO=0 go build -o $@ ./cmd/clusterdctl

out/clusterd.exe: cmd/clusterd/*.go $(SRC_FILES)
	CGO=0 GOOS=windows go build -o $@ ./cmd/clusterd

out/clusterdctl.exe: cmd/clusterdctl/*.go $(SRC_FILES)
	CGO=0 GOOS=windows go build -o $@ ./cmd/clusterdctl

.PHONY: linux-clusterd
linux-clusterd: out/clusterd

.PHONY: linux-clusterdctl
linux-clusterdctl: out/clusterdctl

.PHONY: windows-clusterd
windows-clusterd: out/clusterd.exe

.PHONY: windows-clusterdctl
windows-clusterdctl: out/clusterdctl

.PHONY: linux-all
linux-all:  linux-clusterd linux-clusterdctl

.PHONY: windows-all
windows-all: windows-clusterd windows-clusterdctl

.PHONY: clean-out
clean-out:
	rm -rf out/

PROTO_DIR := proto/network/v1
GEN_DIR   := pkg/proto/network/v1
MODULE    := github.com/rajch/clusterd

.PHONY: proto
proto:
	mkdir -p $(GEN_DIR)
	protoc \
		--go_out=. \
		--go_opt=module=$(MODULE) \
		--go-grpc_out=. \
		--go-grpc_opt=module=$(MODULE) \
		$(PROTO_DIR)/network.proto
