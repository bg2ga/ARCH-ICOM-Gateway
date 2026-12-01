# icom-lan-bridge
#   make            bin/icom-lan-bridge（本机平台，带音频，需要 CGO/C 编译器）
#   make check      go vet + 全部离线测试（不需要电台）
#   make mock       用模拟电台和模拟音频跑起来，给客户端联调用
#   make linux-cat  纯 Go 交叉编译：Linux arm64，只有 CAT/频谱，没有音频
#   make app        macOS 图形程序 bin/IcomLanBridge.app（arm64，macOS 14+，需要 Xcode 命令行工具）
GO ?= go
PKG := ./cmd/icom-lan-bridge
SRC := $(shell find cmd internal -name '*.go') go.mod

all: bin/icom-lan-bridge

bin/icom-lan-bridge: $(SRC)
	$(GO) build -o $@ $(PKG)

check:
	$(GO) vet ./...
	$(GO) test -count=1 -race ./...

mock: bin/icom-lan-bridge
	bin/icom-lan-bridge -config configs/config.example.json

linux-cat:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -tags noaudio -o bin/icom-lan-bridge-linux-arm64 $(PKG)

app:
	mkdir -p bin/app
	MACOSX_DEPLOYMENT_TARGET=14.0 CGO_CFLAGS="-mmacosx-version-min=14.0" CGO_LDFLAGS="-mmacosx-version-min=14.0" \
	  $(GO) build -o bin/app/icom-lan-bridge $(PKG)
	swiftc -O -swift-version 5 -target arm64-apple-macos14.0 \
	  -framework Cocoa -framework SwiftUI -framework AVFoundation \
	  macos/IcomLanBridgeApp.swift -o bin/app/IcomLanBridge
	scripts/build-macos-app.sh bin/app/icom-lan-bridge bin/app/IcomLanBridge bin/IcomLanBridge.app macos/AppIcon.icns

.PHONY: all check mock linux-cat app
