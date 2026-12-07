TARGET=ohmypushbot

# Build with the toolchain that contains the standard-library security fixes.
GO_CMD ?= GOTOOLCHAIN=go1.27.4 go

UPX := $(shell command -v upx 2>/dev/null)

all: build

build:
	$(GO_CMD) build -ldflags "-s -w" -o "$(TARGET)" .

release: build
	$(GO_CMD) version -m "$(TARGET)" > "$(TARGET).buildinfo"
	cd "$(dir $(TARGET))" && sha256sum "$(notdir $(TARGET))" > "$(notdir $(TARGET)).sha256"

compress: build
ifdef UPX
	$(UPX) -9 "$(TARGET)"
else
	@echo "UPX not found, skipping compression."
endif

clean:
	rm -f "$(TARGET)" "$(TARGET).buildinfo" "$(TARGET).sha256"

.PHONY: all build release compress clean
