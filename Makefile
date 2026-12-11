URMAILCTL ?= ../../urmail/bin/urmailctl
SIGNING_KEY ?= $(HOME)/.urmail/official-signing.key
STAGE_DIR := dist/stage

.PHONY: build test pack clean

build:
	GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o plugin.wasm .

test:
	go test ./...

pack: build
	rm -rf $(STAGE_DIR)
	mkdir -p $(STAGE_DIR) dist
	cp plugin.wasm $(STAGE_DIR)/plugin.wasm
	cp manifest.json $(STAGE_DIR)/manifest.json
	cp -R ui $(STAGE_DIR)/ui
	cp -R i18n $(STAGE_DIR)/i18n
	cp -R assets $(STAGE_DIR)/assets
	$(URMAILCTL) plugin pack --dir $(STAGE_DIR) --out dist/external-mail.urplug --key $(SIGNING_KEY)

clean:
	rm -rf dist plugin.wasm
