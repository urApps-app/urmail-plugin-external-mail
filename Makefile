URMAILCTL ?= ../../urmail/bin/urmailctl
ESBUILD ?= $(shell if [ -x ../../urmail/web/node_modules/.bin/esbuild ]; then echo ../../urmail/web/node_modules/.bin/esbuild; else echo npx --yes esbuild; fi)
SIGNING_KEY ?= $(HOME)/.urmail/official-signing.key
STAGE_DIR := dist/stage

.PHONY: build frontend test pack clean

frontend:
	mkdir -p dist
	$(ESBUILD) frontend/src/index.tsx --bundle --format=esm --jsx=automatic --outfile=dist/index.mjs \
		--external:react --external:react-dom --external:react/jsx-runtime \
		--external:@urmail/sdk --external:@urmail/hooks --external:@urmail/ui --external:@urmail/i18n --minify

build: frontend
	GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o plugin.wasm .

test:
	go test ./...

pack: build
	rm -rf $(STAGE_DIR)
	mkdir -p $(STAGE_DIR)/dist dist
	cp plugin.wasm $(STAGE_DIR)/plugin.wasm
	cp manifest.json $(STAGE_DIR)/manifest.json
	cp dist/index.mjs $(STAGE_DIR)/dist/index.mjs
	cp -R i18n $(STAGE_DIR)/i18n
	$(URMAILCTL) plugin pack --dir $(STAGE_DIR) --out dist/external-mail.urplug --key $(SIGNING_KEY)

clean:
	rm -rf dist plugin.wasm
