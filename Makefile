BINARY      := keypun
CONFIG      := keymap.toml
PREFIX      := /usr/local
SYSCONF_DIR := /etc/keypun
SYSTEMD_DIR := /etc/systemd/system

.DEFAULT_GOAL := build

.PHONY: build test vet fmt fmt-check check clean run install uninstall

build: $(BINARY)

$(BINARY): $(wildcard *.go) go.mod go.sum
	go build -o $@ .

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

fmt-check:
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed on:"; gofmt -l .; exit 1)

check: fmt-check vet test

clean:
	rm -f $(BINARY)

# Foreground, ungrabbed sanity check - always run this after editing
# keymap.toml, before ever passing -grab=true.
run: $(BINARY)
	./$(BINARY) -config $(CONFIG) -grab=false -verbose

# Installs the binary, config, and systemd unit, but does not enable the
# service - review $(SYSCONF_DIR)/keymap.toml and read README.md's
# deploy section before `systemctl enable --now keypun`.
install: $(BINARY)
	install -Dm755 $(BINARY) $(PREFIX)/bin/$(BINARY)
	install -Dm644 $(CONFIG) $(SYSCONF_DIR)/keymap.toml
	install -Dm644 keypun.service $(SYSTEMD_DIR)/keypun.service
	@echo "Installed. Next:"
	@echo "  sudo systemctl daemon-reload"
	@echo "  sudo systemctl enable --now keypun"
	@echo "  journalctl -u keypun -f"

# Removes the binary and unit only - leaves $(SYSCONF_DIR)/keymap.toml
# untouched.
uninstall:
	rm -f $(PREFIX)/bin/$(BINARY)
	rm -f $(SYSTEMD_DIR)/keypun.service
